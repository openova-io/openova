// handover.go — the hand-over of a Sovereign to itself.
//
// The parent sends the child its Phase-0 OpenTofu archive and its release
// token (exportTofuArchiveToChild); the child seals both in its OpenBao at
// `secret/catalyst/tofu-phase0-archive` (ReceiveTofuArchive, served by the
// same binary on the child). When the child holds its own state and has
// revoked the parent's access, it releases the parent:
// POST /api/v1/handover/finalise/{id} with the token, served by
// lifecycle.Custody over the parent's side of its children below
// (custodyChildren). The purge, the scan of every place and the custody
// report live in lifecycle/custody.go.
//
// Encryption: the OpenTofu state is base64-wrapped (NOT encrypted in
// transit by this handler — TLS terminates at the Sovereign's gateway
// where the caller speaks https://). At rest in OpenBao the state is
// protected by Vault-API's standard storage encryption.
package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudkeyuse"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// custodyChildren is the parent's side of its children, in memory, for the
// release and the custody report (lifecycle.CustodyStore).
type custodyChildren struct{ h *Handler }

// Custody returns the parent's side of the children of h.
func Custody(h *Handler) lifecycle.CustodyStore { return custodyChildren{h} }

func (c custodyChildren) dep(id string) (*Deployment, bool) {
	if c.h == nil {
		return nil, false
	}
	v, ok := c.h.deployments.Load(id)
	if !ok {
		return nil, false
	}
	dep, ok := v.(*Deployment)
	return dep, ok
}

// Child reads the child now: its record as it would be saved, whether the
// request in memory holds its credential, its watchers and loops, and the
// cluster cache's clients of it.
func (c custodyChildren) Child(id string) (lifecycle.Child, bool) {
	dep, ok := c.dep(id)
	if !ok {
		return lifecycle.Child{}, false
	}
	dep.mu.Lock()
	child := lifecycle.Child{Record: dep.toRecord(), CloudCredential: lifecycle.CredentialHeld(dep.Request)}
	if dep.liveWatcher != nil {
		child.StandingLoops = append(child.StandingLoops, "helm-watch")
	}
	for region, w := range dep.secondaryWatchers {
		if w != nil {
			child.StandingLoops = append(child.StandingLoops, "helm-watch-"+region)
		}
	}
	dep.mu.Unlock()
	child.StandingLoops = append(child.StandingLoops, c.h.Loops.Standing(id)...)
	if f := c.h.K8sCache(); f != nil {
		for _, cl := range f.Clusters() {
			if cl == id || strings.HasPrefix(cl, id+"-") {
				child.ClusterClients = append(child.ClusterClients, cl)
			}
		}
	}
	return child, true
}

// Places are the directories of the parent's stores.
func (c custodyChildren) Places() lifecycle.Places {
	p := lifecycle.Places{Tofu: provisioner.New().WorkDir, Snapshots: lifecycle.SnapshotDir()}
	if c.h == nil {
		return p
	}
	p.Kubeconfigs = []string{c.h.kubeconfigsDir, secondaryKubeconfigsDir()}
	if c.h.jobs != nil {
		p.Jobs = c.h.jobs.Dir()
	}
	if c.h.store != nil {
		p.Records = c.h.store.Dir()
	}
	return p
}

// CompareKeys saves what the parent knows of the child's cloud keys beside the child (package cloudkeyuse). The first
// result stays. orgPoolMu is the lock of the create, so no new deployment takes a key between the comparison and the save.
func (c custodyChildren) CompareKeys(id string) error {
	dep, ok := c.dep(id)
	if !ok {
		return errors.New("the parent has no record of the deployment")
	}
	orgPoolMu.Lock()
	defer orgPoolMu.Unlock()
	dep.mu.Lock()
	before, after, req := dep.custody, dep.custody, dep.Request
	dep.mu.Unlock()
	if before.OperatorCredentialSame != nil {
		return nil
	}
	same, elsewhere, prints := cloudkeyuse.Compare(id, req, provisioner.New().WorkDir, keyHolders(c.h), provisioner.OperatorAccounts)
	after.OperatorCredentialSame, after.CredentialKnownElsewhere = same, elsewhere
	set := func(custody store.Custody, prints map[string]string) {
		dep.mu.Lock()
		defer dep.mu.Unlock()
		dep.custody, dep.Request.CloudCredentialFingerprint = custody, prints
	}
	set(after, prints)
	err := saveDeployment(c.h, dep)
	if err != nil {
		set(before, req.CloudCredentialFingerprint)
	}
	return err
}

// keyHolders returns every deployment here, released and deleted ones too, with the fingerprints of its cloud keys.
func keyHolders(h *Handler) []cloudkeyuse.Holder {
	tofu, out := provisioner.New().WorkDir, cloudkeyuse.Kept(h.store)
	h.deployments.Range(func(_, v any) bool {
		if dep, ok := v.(*Deployment); ok {
			dep.mu.Lock()
			id, status, owner, req := dep.ID, dep.Status, dep.OwnerEmail, dep.Request
			dep.mu.Unlock()
			out = append(out, cloudkeyuse.HolderOf(id, status, owner, req, tofu))
		}
		return true
	})
	return out
}

// Unwatch cancels the child's helm watchers and wakes its standing loops,
// which end once they read that the hand-over is complete.
func (c custodyChildren) Unwatch(id string) {
	if dep, ok := c.dep(id); ok {
		dep.mu.Lock()
		watchers := []*helmwatch.Watcher{dep.liveWatcher}
		for _, w := range dep.secondaryWatchers {
			watchers = append(watchers, w)
		}
		dep.mu.Unlock()
		for _, w := range watchers {
			if w != nil {
				w.Cancel()
			}
		}
		c.h.Loops.Wake(id)
	}
}

// Forget drops the cluster cache's clients of the child and puts the
// redaction marker in place of its credential in memory.
func (c custodyChildren) Forget(id string) {
	dep, ok := c.dep(id)
	if !ok {
		return
	}
	if f := c.h.K8sCache(); f != nil {
		f.RemoveDeployment(id)
	}
	c.h.Loops.Wake(id) // the way in is gone: a loop that still waits ends now
	dep.mu.Lock()
	defer dep.mu.Unlock()
	red := store.Redact(dep.Request)
	dep.Request.Credentials, dep.Request.CredentialsByProvider = red.Credentials, nil
	dep.Request.ObjectStorageAccessKey = red.ObjectStorageAccessKey
	dep.Request.ObjectStorageSecretKey = red.ObjectStorageSecretKey
	dep.Request.KubeconfigBearerToken = ""
}

// Release saves the tombstone and holds it in memory in place of the full
// record. The store refuses a later save of the full record.
func (c custodyChildren) Release(id string, tomb store.Record) error {
	if c.h == nil || c.h.store == nil {
		return errors.New("the parent has no deployment store to save the tombstone in")
	}
	removing.Lock()
	defer removing.Unlock()
	if notifyRegistrar(c.h).RemovingRecord(id) {
		return errors.New("the child is being removed: there is nothing to release")
	}
	if err := c.h.store.Save(tomb); err != nil {
		return err
	}
	c.h.deployments.Store(id, fromRecord(tomb))
	c.EndCaller(id, tomb.Custody.MailService)
	return nil
}

// EndCaller ends the notification caller of a child with an own mail service, then strikes it off the note.
func (c custodyChildren) EndCaller(id, mailService string) {
	notifyRegistrar(c.h).Released(id, mailService, func() {
		defer lifecycle.LockRelease(id)() // a scan under way would count the file of this save as a hold
		if err := c.Strike(id, store.RemoveCaller); err != nil {
			c.h.log.Warn("the note of the removed notification caller was not struck; the next start removes it again", "id", id, "err", err)
		}
	})
}

// Strike takes done off the note of what is still to be removed of a released child.
func (c custodyChildren) Strike(id, done string) error {
	dep, ok := c.dep(id)
	if !ok || c.h.store == nil {
		return store.ErrNotHeld
	}
	dep.mu.Lock() // two strikes reach the disk and the memory in one order
	defer dep.mu.Unlock()
	rec, err := c.h.store.Strike(id, done)
	if err == nil {
		dep.custody = rec.Custody
	}
	return err
}

// refuseReleased answers 409 for a released child: a route that acts on its
// cloud resources or clusters calls it first.
func refuseReleased(w http.ResponseWriter, dep *Deployment) bool {
	dep.mu.Lock()
	status := dep.Status
	dep.mu.Unlock()
	return lifecycle.RefuseReleased(w, status)
}

// tofuArchiveRequest is the body the Catalyst-Zero side POSTs to the
// new Sovereign's /api/v1/handover/tofu-archive endpoint.
type tofuArchiveRequest struct {
	DeploymentID  string `json:"deploymentId"`
	SovereignFQDN string `json:"sovereignFqdn"`
	// Files maps each path (relative to the original workdir) to a
	// base64-encoded blob of the file contents.
	Files map[string]string `json:"files"`
	// CapturedAt is the wall-clock time the archive was built. The new
	// Sovereign stores this alongside the blob for forensic audit.
	CapturedAt string `json:"capturedAt"`
	// ReleaseToken is the child's release token (lifecycle/custody.go): the
	// child seals it with the archive and sends it to release its parent.
	ReleaseToken string `json:"releaseToken,omitempty"`
}

// tofuArchiveResponse is what the receiver returns on success. Empty
// body means 200; the writeJSON path always emits one of these.
type tofuArchiveResponse struct {
	OK         bool   `json:"ok"`
	StoredAt   string `json:"storedAt,omitempty"`
	SecretPath string `json:"secretPath,omitempty"`
	Error      string `json:"error,omitempty"`
}

// markHandedOver records phase HandedOver in the cutover status ConfigMap
// once the custody bundle is stored. An absent phase means Bootstrapping;
// a phase already recorded (HandedOver or Independent) is never changed.
func markHandedOver(ctx context.Context, deps *cutoverDeps) error {
	status, err := readCutoverStatus(ctx, deps)
	if err != nil || strings.TrimSpace(status["phase"]) != "" {
		return err
	}
	return patchCutoverStatus(ctx, deps, map[string]string{"phase": "HandedOver"})
}

// ReceiveTofuArchive handles POST /api/v1/handover/tofu-archive. This
// endpoint is served by the SAME catalyst-api binary; production
// containers running on a Sovereign accept the inbound POST and seal
// the archive into their local OpenBao. Catalyst-Zero exposes the same
// route too — it never receives legitimate POSTs (Catalyst-Zero is the
// SENDER) but a misrouted call lands on a 503 instead of a 404, which
// is an explicit "wrong target" diagnostic for the operator.
//
// The receiver-side check is "does this binary have an OpenBao client
// configured" — production Sovereigns set CATALYST_OPENBAO_ADDR +
// CATALYST_OPENBAO_TOKEN env vars and the in-memory client is non-nil;
// Catalyst-Zero leaves them unset and returns 503.
//
// Path: secret/catalyst/tofu-phase0-archive (KV-v2). The entry is the index
// of the bundle: {capturedAt, deploymentId, sovereignFqdn} and where its files
// lie. They lie in parts below it, because the archive grows with each region
// and the store takes at most 1 MiB for one entry (package custodybundle).
func (h *Handler) ReceiveTofuArchive(w http.ResponseWriter, r *http.Request) {
	client := h.openbao
	// #3374: the client may now be wired ADDR-ONLY (SSO auth_url path) —
	// the seal path additionally needs the token. Both absences mean
	// "not a handover target"; same 503 semantics as before.
	if client == nil || strings.TrimSpace(client.Token) == "" {
		writeJSON(w, http.StatusServiceUnavailable, tofuArchiveResponse{
			OK:    false,
			Error: "openbao client not configured: this catalyst-api is not configured as a handover target (CATALYST_OPENBAO_ADDR + CATALYST_OPENBAO_TOKEN must be set on the new Sovereign's catalyst-api Pod)",
		})
		return
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20)) // 64 MiB cap
	if err != nil {
		writeJSON(w, http.StatusBadRequest, tofuArchiveResponse{
			OK:    false,
			Error: "read body: " + err.Error(),
		})
		return
	}
	var body tofuArchiveRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, tofuArchiveResponse{
			OK:    false,
			Error: "invalid body: " + err.Error(),
		})
		return
	}
	if strings.TrimSpace(body.DeploymentID) == "" || strings.TrimSpace(body.SovereignFQDN) == "" {
		writeJSON(w, http.StatusBadRequest, tofuArchiveResponse{
			OK:    false,
			Error: "deploymentId and sovereignFqdn are required",
		})
		return
	}
	if len(body.Files) == 0 {
		writeJSON(w, http.StatusBadRequest, tofuArchiveResponse{
			OK:    false,
			Error: "files map must contain at least one entry",
		})
		return
	}

	storedAt := time.Now().UTC().Format(time.RFC3339)
	sealed := map[string]any{
		"deploymentId":  body.DeploymentID,
		"sovereignFqdn": body.SovereignFQDN,
		"capturedAt":    body.CapturedAt,
		"storedAt":      storedAt,
	}
	if body.ReleaseToken != "" {
		sealed["releaseToken"] = body.ReleaseToken
	}
	if err := custodybundle.Write(r.Context(), openbao.KV{Client: client, Mount: "secret"}, sealed, body.Files); err != nil {
		h.log.Error("openbao write tofu archive failed",
			"deploymentId", body.DeploymentID,
			"sovereignFqdn", body.SovereignFQDN,
			"err", err,
		)
		writeJSON(w, http.StatusBadGateway, tofuArchiveResponse{
			OK:    false,
			Error: "seal archive: " + err.Error(),
		})
		return
	}
	h.log.Info("openbao tofu archive sealed",
		"deploymentId", body.DeploymentID,
		"sovereignFqdn", body.SovereignFQDN,
		"secretPath", "secret/"+custodybundle.Path,
	)
	// Read before the mark: a repeated archive is sealed again and starts nothing.
	repeated, _ := h.sovereignHandedOver(r.Context())
	if deps, derr := h.cutoverDepsFor(); derr == nil {
		if perr := markHandedOver(r.Context(), deps); perr != nil {
			h.log.Warn("handover: phase HandedOver not recorded in the cutover status ConfigMap", "err", perr)
		}
	}

	// Fire the Self-Sovereignty Cutover engine now that the durable
	// handover marker is sealed (issue #933 / #3052).
	// ──────────────────────────────────────────────────────────────────
	// The in-cluster auto-trigger (HandleCutoverInternalTrigger, source=
	// "internal") fires ONCE at chart-install, long before handover, and
	// defers at the handover-completion gate (425). So the FIRST archive starts
	// the engine here; later starts belong to cutover_reconciler.go or the operator.
	//
	// We seal the archive THEN fire: the archive is present by definition at
	// this point, so the engine runs with source="handover" (gate skipped —
	// re-checking the marker we just wrote would be redundant and could race
	// the OpenBao read). The spawn is async (background context) so a slow
	// multi-step cutover never blocks the handover 200; the operator polls
	// /cutover/status or /cutover/events for progress. A Sovereign WITHOUT
	// the cutover chart installed (cutoverDepsFor errors, or no step
	// ConfigMaps) still succeeds the handover — the fire is best-effort.
	//
	// Runtime-overridable per docs/PRINCIPLES.md #4: set
	// CATALYST_FIRE_CUTOVER_ON_HANDOVER=false to keep the cutover a
	// deliberate operator action (the BSS CTA still fires it).
	if fireCutoverOnHandover() && !repeated {
		deps, derr := h.cutoverDepsFor()
		if derr != nil {
			h.log.Info("handover seal: cutover auto-fire skipped (cutover not configured on this Sovereign)",
				"detail", derr.Error(),
			)
		} else {
			go func() {
				res, ferr := h.fireCutoverEngine(context.Background(), deps, "handover")
				if ferr != nil {
					h.log.Error("handover seal: cutover engine fire failed",
						"err", ferr,
					)
					return
				}
				h.log.Info("handover seal: cutover engine fired",
					"outcome", res.outcome,
				)
			}()
		}
	}

	writeJSON(w, http.StatusOK, tofuArchiveResponse{
		OK:         true,
		StoredAt:   storedAt,
		SecretPath: "secret/" + custodybundle.Path,
	})
}

// buildTofuArchive walks the per-deployment OpenTofu workdir and returns
// a map[relpath]→base64(content) suitable for embedding in the
// tofuArchiveRequest body.
//
// We deliberately include *every* regular file under the workdir,
// including symlinks-target files (the workdir contains a symlinked
// copy of /infra/hetzner/ per provisioner.stageModule). Filtering would
// risk losing terraform.tfstate / *.tf / lock files an operator may
// later need to bring up disaster-recovery from a Sovereign that is
// itself destroyed. The full archive is sealed in OpenBao on the
// Sovereign side; the operator's recovery procedure is:
//
//	bao kv get -mount=secret catalyst/tofu-phase0-archive
//	bao kv get -mount=secret -field=data catalyst/tofu-phase0-archive/<sha256>/<000...>
//
// The first is the index (`parts`, `sha256`), the second each part, base64;
// joined in order they are the JSON object path -> base64(content).
//
// Empty workdir (already cleaned by a prior wipe / dry-run) is not an
// error — buildTofuArchive returns an empty map, and
// exportTofuArchiveToChild then has nothing to send.
func buildTofuArchive(workdir string) (map[string]string, error) {
	out := make(map[string]string)
	if workdir == "" {
		return out, nil
	}
	info, err := os.Stat(workdir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, fmt.Errorf("stat workdir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workdir %s is not a directory", workdir)
	}
	err = filepath.Walk(workdir, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fi.IsDir() {
			return nil
		}
		// Skip irregular files (devices, sockets) and symlinks. The
		// stageModule symlink targets resolve via os.Stat following but
		// filepath.Walk uses Lstat; a HelmRelease-class symlinked source
		// tree should NOT be archived (it is the canonical /infra/hetzner
		// module, recoverable from git).
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		// Cap individual file size at 16 MiB. terraform.tfstate is
		// typically <100 KiB; anything larger smells like a leaked
		// log or an unclean workdir.
		if fi.Size() > 16<<20 {
			return fmt.Errorf("file %s exceeds 16MiB cap (%d bytes)", path, fi.Size())
		}
		data, err := provisioner.ReadWorkFile(path) // the Sovereign gets the state opened
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		rel, err := filepath.Rel(workdir, path)
		if err != nil {
			return fmt.Errorf("relpath %s: %w", path, err)
		}
		out[rel] = base64.StdEncoding.EncodeToString(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetOpenBao wires an openbao.Client into the Handler. Called by
// catalyst-api's main.go on a Sovereign cluster (CATALYST_OPENBAO_ADDR
// + CATALYST_OPENBAO_TOKEN env vars present); Catalyst-Zero leaves them
// unset and the receiver returns 503.
//
// Tests inject a httptest-backed client via this method.
func (h *Handler) SetOpenBao(c *openbao.Client) {
	h.openbao = c
}

// SetHandoverTargetURL overrides the URL the tofu-archive export posts
// to. Production passes "" so the default
// `https://api.<sovereignFQDN>/api/v1/handover/tofu-archive` applies.
// Tests inject a httptest.Server URL.
func (h *Handler) SetHandoverTargetURL(url string) {
	h.handoverTargetURL = url
}

// SetHandoverHTTPClient overrides the HTTP client used by the
// tofu-archive export. Tests inject a client that bypasses TLS.
func (h *Handler) SetHandoverHTTPClient(c *http.Client) {
	h.handoverHTTPClient = c
}
