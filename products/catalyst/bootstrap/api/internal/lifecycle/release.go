package lifecycle

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Release delivery after cutover (#7922).
//
// A release is a release candidate ref rc/<id> that passed the cut. A Sovereign
// that has cut over follows the branch main of its own Gitea: the release it was
// installed from plus its own commits. PUT /api/v1/sovereign/release, called by a
// sovereign-admin, starts one Job that pulls a later candidate:
//
//  1. stage, in every region: fetch rc/<id> from the upstream repository, merge
//     it into that region's main (every commit of the Sovereign stays), apply the
//     region's pivot to what the candidate added, push the result as
//     release/<id>. A conflicted file whose region side is only the region's
//     registry rewrite is taken from the candidate (deleted when it deletes it);
//     any other merge conflict in any region names the files and moves
//     nothing. A dry run stops here and pushes nothing.
//     Then the cutover chart of the staged commit, verified to be the one the
//     candidate pins, is rendered: the rest of the delivery runs the
//     candidate's mechanism, never the installed one (release_job.go).
//  2. prewarm: the candidate's cutover step harbor-prewarm, reading the pins of release/<id>, copies
//     every chart and image they declare into the Sovereign's registry and stops
//     by name on any it cannot copy. Its upstream credential is the request's
//     credential, with which the route signs in to the registry and which it
//     keeps in the Secret it makes for the delivery (release_credential.go);
//     the stage copies it into every follower region (harbor-prewarm's follower leg
//     reads it there); every end of the delivery deletes it in every region,
//     and a failed prewarm is recorded as phase failed with the step and its
//     cause.
//  3. promote: if no region's main moved since stage, push release/<id> as main
//     in every region, a fast-forward the server checks. Never a force push.
//
// One region at a time (SOV-521). A request may name a region: primary, or a
// follower's name, as the state ConfigMap names them. Stage and prewarm run in
// every region as above, so a conflict anywhere moves nothing; promote checks
// and pushes that region only. Without a region every region is promoted, the
// followers first. A request with rollback and a region puts that region back
// to the main recorded at the stage of the request that promoted it: refused
// unless the region's main is still the commit that promote pushed, it pushes
// one commit whose tree is the recorded main's and whose parent is the
// promoted commit, a fast-forward, so Flux applies the earlier tree and no
// force push is ever made. It runs no stage and no prewarm. Across the
// requests of one candidate the state keeps, per region, <region>.promotedFrom,
// <region>.promotedTo and <region>.phase. A region request reaches only a
// candidate whose release-run.sh has the phase rollback (the stage refuses any
// other, nothing moved); a rollback needs the recorded promote, which only
// such a release-run.sh records.
//
// GET /api/v1/sovereign/release answers the state the Job records in the
// ConfigMap sovereign-release, with the step the Job runs now.
//
// The candidate cut (scripts/release-candidate.sh) creates an unsigned branch
// ref, so there is no signature to check. CATALYST_RELEASE_SIGNATURE names the
// policy: unset or "unverified" delivers and records "unverified"; any other
// value, "required" among them, refuses every request until the cut signs.

const (
	envReleaseSignature  = "CATALYST_RELEASE_SIGNATURE"
	signatureUnverified  = "unverified"
	envCutoverNamespace  = "CATALYST_CUTOVER_NAMESPACE"
	envCutoverStatusCM   = "CATALYST_CUTOVER_STATUS_CONFIGMAP"
	defaultCutoverNS     = "catalyst"
	defaultCutoverStatus = "self-sovereign-cutover-status"
	releaseReadTimeout   = 20 * time.Second
	maxReleaseBody       = 4096
)

var (
	candidateID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)
	commitID    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// regionStateKeys are the keys the state keeps per region across the requests
// of one candidate, as <region>.<key> (SOV-521).
var regionStateKeys = []string{"promotedFrom", "promotedTo", "phase"}

// keptRegionState is the per-region state of the earlier requests that a
// request for candidate keeps: all of it when the state is of that candidate,
// none otherwise.
func keptRegionState(cur map[string]string, candidate string) map[string]string {
	out := map[string]string{}
	if cur["candidate"] != candidate {
		return out
	}
	for k, v := range cur {
		for _, s := range regionStateKeys {
			if r, ok := strings.CutSuffix(k, "."+s); ok && r != "" {
				out[k] = v
			}
		}
	}
	return out
}

// promotedView is the per-region state as GET answers it:
// {"<region>": {"promotedFrom": ..., "promotedTo": ..., "phase": ...}}.
func promotedView(data map[string]string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for k, v := range data {
		for _, s := range regionStateKeys {
			if r, ok := strings.CutSuffix(k, "."+s); ok && r != "" {
				if out[r] == nil {
					out[r] = map[string]string{}
				}
				out[r][s] = v
			}
		}
	}
	return out
}

// ReleaseRoute serves PUT and GET /api/v1/sovereign/release.
type ReleaseRoute struct {
	log     *slog.Logger
	clients func() (kubernetes.Interface, error)
	now     func() time.Time
	getenv  func(string) string
	// checkCredential signs in to the upstream registry with the request's
	// credential: nil, an *errCredentialRefused, or why it could not be asked.
	checkCredential func(context.Context, registryCredential) error

	// Git commits the version form to the fleet repository (pin); nil
	// refuses that form. FQDN is this Sovereign's, the folder clusters/<fqdn>/.
	Git  releaseGit
	FQDN string
	// bomPresent reports whether the registry at scheme://host holds the
	// manifest repo:tag, read with login, or why it could not be read.
	bomPresent func(ctx context.Context, scheme, host, repo, tag string, login registryLogin) (bool, error)
	// kitVerified answers nil when the kit repo:tag at scheme://host carries
	// a signature that verifies with publicKey, read with login.
	kitVerified func(ctx context.Context, scheme, host, repo, tag string, login registryLogin, publicKey []byte) error
	// fluxGet reads a Flux object by its API path from a region's cluster.
	fluxGet func(ctx context.Context, cs kubernetes.Interface, path string) ([]byte, error)
	// followerClients is a client of a follower region's cluster, built
	// from its kubeconfig.
	followerClients func(kubeconfig []byte) (kubernetes.Interface, error)
}

// releaseGit is the commit library as the release route uses it: a repeated
// move answers the commit that made it, the last commit of a catalogue it wrote.
type releaseGit interface {
	gitwrite.Writer
	LastCommit(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) (string, error)
}

// NewReleaseRoute returns the route with the cluster this pod runs in.
func NewReleaseRoute(log *slog.Logger) *ReleaseRoute {
	return &ReleaseRoute{log: log, clients: jobauth.InCluster, now: time.Now, getenv: os.Getenv,
		checkCredential: registryProbe{client: &http.Client{Timeout: registryCheckDeadline}}.check,
		bomPresent:      probeBOM, followerClients: kubeconfigClients, kitVerified: verifyKit, fluxGet: fluxRead}
}

// SovereignAdmin reports whether a session may deliver a release: the realm
// role catalyst-admin or catalyst-owner, or the tier admin or owner. No claims,
// an Organization-scoped tier and every other role are refused.
func SovereignAdmin(c *auth.Claims) bool {
	if c == nil {
		return false
	}
	if c.HasRealmRole("catalyst-admin") || c.HasRealmRole("catalyst-owner") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(c.Tier)) {
	case "admin", "owner":
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, code int, errCode, detail string) {
	writeJSON(w, code, map[string]string{"error": errCode, "detail": detail})
}

func (rt *ReleaseRoute) namespace() string {
	if v := strings.TrimSpace(rt.getenv(envCutoverNamespace)); v != "" {
		return v
	}
	return defaultCutoverNS
}

// cutoverHelmRelease is <namespace>/<name> of the installed cutover chart's
// HelmRelease, whose values the candidate's mechanism is rendered with.
func (rt *ReleaseRoute) cutoverHelmRelease() string {
	if v := strings.TrimSpace(rt.getenv(envCutoverHelmRelease)); v != "" {
		return v
	}
	return defaultCutoverHelmRelease
}

func (rt *ReleaseRoute) cutoverStatus() string {
	if v := strings.TrimSpace(rt.getenv(envCutoverStatusCM)); v != "" {
		return v
	}
	return defaultCutoverStatus
}

// Request handles PUT /api/v1/sovereign/release with the body
// {"candidate": "<id>", "dryRun": false, "credential": {"registry": "ghcr.io",
// "username": "<user>", "password": "<password or token>"}, "region": "<region>",
// "rollback": false}; region and rollback are optional (SOV-521). A delivery
// needs the credential: the route signs in to the registry with it (a sign-in,
// not read access to the pinned packages, which the prewarm proves), and
// refuses, naming why, before anything is written; then it keeps it in the
// pull Secret it makes for the delivery (release_credential.go). A dry run and
// a rollback copy nothing from the registry, so they refuse a credential: it
// would travel for nothing. The field pullSecret, a Secret a sovereign-admin
// made by hand, is removed and refused. A body with version, channel or auto
// and without candidate is the version form, served by pin (SOV-520).
func (rt *ReleaseRoute) Request(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignAdmin(claims) {
		refuse(w, http.StatusForbidden, "forbidden", "a release is delivered by a sovereign-admin (tier admin or owner)")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReleaseBody))
	if err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", err.Error())
		return
	}
	if pinForm(body) {
		rt.pin(w, r, claims, body)
		return
	}
	var req releaseRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", err.Error())
		return
	}
	if req.RemovedPullSecret != nil {
		refuse(w, http.StatusBadRequest, "pull-secret-removed",
			`pullSecret is removed: the route makes the delivery's pull Secret itself, so nothing is made by hand on the Sovereign. Send the upstream registry's credential in the request instead, as credential {"registry": "`+upstreamRegistry+`", "username": "<user>", "password": "<password or token>"}; nothing was staged`)
		return
	}
	if !candidateID.MatchString(req.Candidate) {
		refuse(w, http.StatusBadRequest, "bad-candidate", "candidate is the id of a release candidate ref rc/<id>: <yyyymmddThhmmssZ>-<first 7 hex of the commit>")
		return
	}
	if req.Rollback {
		switch {
		case req.Region == "":
			refuse(w, http.StatusBadRequest, "rollback-without-region", "a rollback puts one region back: name it in region (primary, or a follower's name)")
			return
		case req.DryRun:
			refuse(w, http.StatusBadRequest, "rollback-dry-run", "a rollback runs no stage, so it has no dry run: leave dryRun out of a rollback")
			return
		case req.Credential != nil:
			refuse(w, http.StatusBadRequest, "rollback-credential",
				"a rollback runs no prewarm and copies no chart or image: leave credential out of a rollback")
			return
		}
	}
	if req.DryRun && req.Credential != nil {
		refuse(w, http.StatusBadRequest, "dry-run-credential",
			"a dry run copies nothing from the registry and uses no credential: leave credential out of a dry run, and send it with the delivery")
		return
	}
	if p := strings.TrimSpace(rt.getenv(envReleaseSignature)); p != "" && p != signatureUnverified {
		refuse(w, http.StatusPreconditionFailed, "signature-required",
			fmt.Sprintf("%s=%s asks for a verified release, and candidate refs are cut unsigned (scripts/release-candidate.sh signs nothing), so no candidate can pass", envReleaseSignature, p))
		return
	}
	cs, err := rt.clients()
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "cluster-unreachable", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), releaseReadTimeout)
	defer cancel()
	ns := rt.namespace()

	st, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, rt.cutoverStatus(), metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		refuse(w, http.StatusBadGateway, "status-read-failed", err.Error())
		return
	}
	if err != nil || st.Data["cutoverComplete"] != "true" {
		refuse(w, http.StatusConflict, "not-cut-over",
			"this Sovereign has not completed its cutover: its Flux still follows the upstream candidate ref, so a later release is a change of that ref, not a delivery")
		return
	}
	if running, err := activeReleaseJob(ctx, cs, ns); err != nil {
		refuse(w, http.StatusBadGateway, "job-list-failed", err.Error())
		return
	} else if running != "" {
		refuse(w, http.StatusConflict, "release-in-progress", "the release Job "+running+" is running")
		return
	}
	// A pull Secret an earlier delivery left (its Job killed before it could
	// delete it) is removed when the next request arrives: no Job runs.
	if removed, err := removeReleasePullSecret(ctx, cs, ns); err != nil {
		refuse(w, http.StatusBadGateway, "credential-cleanup-failed", fmt.Sprintf("cannot remove the pull Secret %s/%s an earlier delivery left: %v", ns, releasePullSecret, err))
		return
	} else if removed && rt.log != nil {
		rt.log.Info("release: removed the pull Secret an earlier delivery left", "secret", ns+"/"+releasePullSecret)
	}
	in, err := readReleaseInputs(ctx, cs, ns)
	if in != nil {
		in.cutoverRelease = rt.cutoverHelmRelease()
	}
	var dep *dependencyError
	if errors.As(err, &dep) {
		refuse(w, http.StatusFailedDependency, "cutover-chart-incomplete", dep.Error())
		return
	} else if err != nil {
		refuse(w, http.StatusBadGateway, "cutover-chart-read-failed", err.Error())
		return
	}
	if req.Region != "" && !in.hasRegion(req.Region) {
		followers := "none"
		if len(in.followerNames) > 0 {
			followers = strings.Join(in.followerNames, ", ")
		}
		refuse(w, http.StatusBadRequest, "bad-region",
			fmt.Sprintf("region %q is not a region of this Sovereign: name %s, or a follower region (%s)", req.Region, primaryRegion, followers))
		return
	}
	prev, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, ReleaseStatusConfigMap, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		refuse(w, http.StatusBadGateway, "status-read-failed", err.Error())
		return
	}
	kept := map[string]string{}
	if err == nil {
		kept = keptRegionState(prev.Data, req.Candidate)
	}
	if req.Rollback {
		from, to := kept[req.Region+".promotedFrom"], kept[req.Region+".promotedTo"]
		if !commitID.MatchString(from) || !commitID.MatchString(to) {
			refuse(w, http.StatusConflict, "not-promoted",
				fmt.Sprintf("no promote of region %s by rc/%s is recorded in %s/%s (%s.promotedFrom, %s.promotedTo): a rollback puts back the main a promote of this candidate recorded, and only a release-run.sh with the phase rollback records it; nothing moved",
					req.Region, req.Candidate, ns, ReleaseStatusConfigMap, req.Region, req.Region))
			return
		}
		in.promotedFrom, in.promotedTo = from, to
	} else if !req.DryRun {
		if code, why := credentialProblem(req.Credential); code != "" {
			refuse(w, http.StatusUnprocessableEntity, code, why)
			return
		}
		var refused *errCredentialRefused
		if err := rt.checkCredential(ctx, *req.Credential); errors.As(err, &refused) {
			refuse(w, http.StatusUnprocessableEntity, "registry-credential-refused",
				refused.Error()+": send a credential that may pull from "+upstreamRegistry+"; nothing was staged")
			return
		} else if err != nil {
			refuse(w, http.StatusBadGateway, "registry-unreachable",
				"cannot ask "+upstreamRegistry+" whether it takes the credential: "+err.Error()+"; nothing was staged")
			return
		}
	}

	now := rt.now().UTC()
	name := fmt.Sprintf("sovereign-release-%d", now.Unix())
	who := "unattributed"
	if claims.Email != "" {
		who = claims.Email
	}
	labels := map[string]string{
		"app.kubernetes.io/part-of":   releaseComponent,
		"app.kubernetes.io/component": releaseComponent,
		releaseCandidateLabel:         req.Candidate,
	}
	annotations := map[string]string{"catalyst.openova.io/requested-by": who}
	job, scripts, err := composeRelease(in, req, ns, name, labels, annotations)
	if errors.As(err, &dep) {
		refuse(w, http.StatusFailedDependency, "cutover-chart-incomplete", dep.Error())
		return
	} else if err != nil {
		refuse(w, http.StatusInternalServerError, "compose-failed", err.Error())
		return
	}
	followerPrewarm := "no follower region"
	if in.followers > 0 {
		followerPrewarm = "unknown until the stage renders the candidate's step 03, which is the one that runs"
	}
	mechanism := "unknown until the stage renders it: the cutover chart rc/" + req.Candidate + " pins, from its own tree; the installed one only bootstraps the delivery"
	if req.Rollback {
		followerPrewarm = "none: a rollback runs no prewarm"
		mechanism = "the installed release scripts: a rollback runs no stage, so no candidate is rendered"
	}
	// The state names where the credential is held, never the credential.
	heldIn := "none: a dry run uses no credential"
	if req.Rollback {
		heldIn = "none: a rollback uses no credential"
	}
	var pull *corev1.Secret
	if len(credentialEnv(req)) > 0 {
		heldIn = "signed in to " + upstreamRegistry + " (read access to the packages the release pins is proven by its prewarm); held in the Secret " + ns + "/" + releasePullSecret + " for this delivery only, and deleted in every region when it ends"
		if pull, err = pullSecretFor(ns, name, req.Candidate, *req.Credential); err != nil {
			refuse(w, http.StatusInternalServerError, "compose-failed", err.Error())
			return
		}
	}
	status := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: ReleaseStatusConfigMap, Namespace: ns, Labels: map[string]string{"app.kubernetes.io/component": releaseComponent}},
		Data: map[string]string{
			"candidate":       req.Candidate,
			"dryRun":          boolString(req.DryRun),
			"credential":      heldIn,
			"job":             name,
			"phase":           "requested",
			"requestedBy":     who,
			"requestedAt":     now.Format(time.RFC3339),
			"updatedAt":       now.Format(time.RFC3339),
			"regions":         strconv.Itoa(1 + in.followers),
			"followerPrewarm": followerPrewarm,
			"mechanism":       mechanism,
			"signature":       signatureUnverified + ": candidate refs are cut unsigned (scripts/release-candidate.sh); " + envReleaseSignature + "=required refuses every request until the cut signs",
		},
	}
	for k, v := range kept {
		status.Data[k] = v
	}
	if req.Region != "" {
		status.Data["region"] = req.Region
	}
	if req.Rollback {
		status.Data["rollback"] = "true"
	}
	for _, cm := range []*corev1.ConfigMap{scripts, status} {
		if err := putConfigMap(ctx, cs, cm); err != nil {
			refuse(w, http.StatusBadGateway, "write-failed", err.Error())
			return
		}
	}
	made, err := cs.BatchV1().Jobs(ns).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		refuse(w, http.StatusBadGateway, "job-create-failed", err.Error())
		return
	}
	// The pull Secret after the Job, owned by it: the garbage collector deletes
	// it with the Job, which its ttlSecondsAfterFinished (releaseTTLSeconds)
	// deletes after it ends, killed or not. The stage reads it only at its end,
	// minutes on.
	if pull != nil {
		pull.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: made.Name, UID: made.UID}}
		if err := makeReleasePullSecret(ctx, cs, pull); err != nil {
			why := fmt.Sprintf("cannot make the pull Secret %s/%s: %v; the Job %s was deleted and nothing was staged", ns, releasePullSecret, err, name)
			bg := metav1.DeletePropagationBackground
			if derr := cs.BatchV1().Jobs(ns).Delete(context.WithoutCancel(ctx), name, metav1.DeleteOptions{PropagationPolicy: &bg}); derr != nil {
				why = fmt.Sprintf("cannot make the pull Secret %s/%s: %v; the Job %s could not be deleted (%v): its stage fails when it finds no pull Secret, and nothing moves", ns, releasePullSecret, err, name, derr)
			}
			status.Data["phase"], status.Data["message"] = "failed", why
			_ = putConfigMap(context.WithoutCancel(ctx), cs, status)
			refuse(w, http.StatusBadGateway, "credential-write-failed", why)
			return
		}
	}
	if rt.log != nil {
		rt.log.Info("release requested", "candidate", req.Candidate, "dryRun", req.DryRun, "region", req.Region, "rollback", req.Rollback, "job", name, "by", who)
	}
	writeJSON(w, http.StatusAccepted, releaseView(status.Data, job, nil))
}

// putConfigMap creates cm, or replaces the data of the one that exists.
func putConfigMap(ctx context.Context, cs kubernetes.Interface, cm *corev1.ConfigMap) error {
	cur, err := cs.CoreV1().ConfigMaps(cm.Namespace).Get(ctx, cm.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cs.CoreV1().ConfigMaps(cm.Namespace).Create(ctx, cm, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	cur.Data, cur.Labels = cm.Data, cm.Labels
	_, err = cs.CoreV1().ConfigMaps(cm.Namespace).Update(ctx, cur, metav1.UpdateOptions{})
	return err
}

// activeReleaseJob names a release Job that has not ended, or "".
func activeReleaseJob(ctx context.Context, cs kubernetes.Interface, ns string) (string, error) {
	jobs, err := cs.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=" + releaseComponent})
	if err != nil {
		return "", err
	}
	for i := range jobs.Items {
		if jobState(&jobs.Items[i]) == "running" {
			return jobs.Items[i].Name, nil
		}
	}
	return "", nil
}

func jobState(j *batchv1.Job) string {
	if j == nil {
		return "missing"
	}
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return "succeeded"
		case batchv1.JobFailed:
			return "failed"
		}
	}
	return "running"
}

// releaseView is the answer of both routes: the recorded state, the state of
// the Job and of the step it runs now, and per region what its promote and
// rollback recorded (promoted).
func releaseView(data map[string]string, job *batchv1.Job, pods []corev1.Pod) map[string]any {
	v := map[string]any{"status": data, "phase": data["phase"], "job": data["job"], "jobState": jobState(job)}
	if p := promotedView(data); len(p) > 0 {
		v["promoted"] = p
	}
	if s := data["failedStep"]; s != "" {
		v["failedStep"] = s
	}
	if job == nil {
		return v
	}
	for _, p := range pods {
		for _, list := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
			for _, c := range list {
				switch {
				case c.State.Running != nil:
					v["step"] = c.Name
				case c.State.Terminated != nil && c.State.Terminated.ExitCode != 0:
					v["failedStep"] = c.Name
				}
			}
		}
	}
	if jobState(job) == "failed" {
		switch data["phase"] {
		case "requested", "staging", "staged", "promoting", "rolling-back":
			v["phase"] = "failed"
		}
	}
	return v
}

// Status handles GET /api/v1/sovereign/release.
func (rt *ReleaseRoute) Status(w http.ResponseWriter, r *http.Request) {
	if !SovereignAdmin(auth.ClaimsFromContext(r.Context())) {
		refuse(w, http.StatusForbidden, "forbidden", "the release state is read by a sovereign-admin (tier admin or owner)")
		return
	}
	cs, err := rt.clients()
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "cluster-unreachable", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), releaseReadTimeout)
	defer cancel()
	ns := rt.namespace()
	st, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, ReleaseStatusConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		view := map[string]any{"phase": "none", "status": map[string]string{}}
		if regions := rt.regionStates(r.Context(), cs); regions != nil {
			view["regions"] = regions
		}
		writeJSON(w, http.StatusOK, view)
		return
	} else if err != nil {
		refuse(w, http.StatusBadGateway, "status-read-failed", err.Error())
		return
	}
	var job *batchv1.Job
	var pods []corev1.Pod
	if name := st.Data["job"]; name != "" {
		if j, err := cs.BatchV1().Jobs(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			job = j
			if pl, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + name}); err == nil {
				pods = pl.Items
			}
		} else if !apierrors.IsNotFound(err) {
			refuse(w, http.StatusBadGateway, "job-read-failed", err.Error())
			return
		}
	}
	// The delivery Job the candidate's mechanism runs: its step follows the
	// bootstrap's, so prewarm and promote are named while they run.
	if name := st.Data["deliveryJob"]; name != "" && job != nil {
		if pl, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + name}); err == nil {
			pods = append(pods, pl.Items...)
		}
	}
	view := releaseView(st.Data, job, pods)
	if regions := rt.regionStates(r.Context(), cs); regions != nil {
		view["regions"] = regions
	}
	writeJSON(w, http.StatusOK, view)
}

// The version form of PUT /api/v1/sovereign/release (SOV-520), {"version":
// "2.3.0", "channel": "stable", "auto": false} with one field at least, sets
// RELEASE_VERSION, RELEASE_CHANNEL and RELEASE_AUTO in the sovereign-variables
// of every region in one commit; the CronJob release-sync reads the channel and
// auto. A version also moves, in that commit, every region's catalogue
// platform/root/source-catalog.yaml to its tag (release_catalog.go, FND-142):
// Flux applies the kit of that tag. A version is committed only when every
// moving region's registry holds <REGISTRY_PATH_RELEASE>/catalyst-bom:<version>
// (release-sync copies the closure before the tag) and a kit of that tag signed
// by the region's release key, every moving region has a maintenance window
// open, the last move converged, and it is not lower than the running release;
// {"version": <previous>, "rollback": true} goes back while a move has not
// converged. A version may be a candidate id only on a Sovereign installed
// from the candidates. A body with candidate is the candidate form of Request.

// releaseChannels are the values of RELEASE_CHANNEL.
var releaseChannels = []string{"stable", "candidate", "edge"}

// manifestAccept is the Accept header of a manifest read.
const manifestAccept = "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"

type releasePin struct {
	Version  *string `json:"version"`
	Channel  *string `json:"channel"`
	Auto     *bool   `json:"auto"`
	Rollback *bool   `json:"rollback"`
}

// pinForm reports whether body is of the version form: a JSON object with
// version, channel or auto and without candidate. Every other body, one that is
// not JSON among them, is read as the candidate form.
func pinForm(body []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return false
	}
	if _, ok := fields["candidate"]; ok {
		return false
	}
	for _, k := range []string{"version", "channel", "auto", "rollback"} {
		if _, ok := fields[k]; ok {
			return true
		}
	}
	return false
}

// pin serves the version form.
func (rt *ReleaseRoute) pin(w http.ResponseWriter, r *http.Request, claims *auth.Claims, body []byte) {
	var req releasePin
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", err.Error())
		return
	}
	var keys, values []string
	if req.Version != nil {
		if v := *req.Version; !upstream.IsCandidateID(v) && !upstream.IsReleaseVersion(v) {
			refuse(w, http.StatusBadRequest, "bad-version", "version is a release version, <major>.<minor>.<patch> with an optional -<pre-release>, or the id of a staged candidate on a Sovereign installed from the candidates")
			return
		}
		keys, values = append(keys, "RELEASE_VERSION"), append(values, *req.Version)
	}
	rollback := req.Rollback != nil && *req.Rollback
	if rollback && req.Version == nil {
		refuse(w, http.StatusBadRequest, "bad-body", "a rollback names the version it goes back to: the release that ran before the move")
		return
	}
	if req.Channel != nil {
		if !slices.Contains(releaseChannels, *req.Channel) {
			refuse(w, http.StatusBadRequest, "bad-channel", "channel is one of "+strings.Join(releaseChannels, ", "))
			return
		}
		keys, values = append(keys, "RELEASE_CHANNEL"), append(values, *req.Channel)
	}
	if req.Auto != nil {
		keys, values = append(keys, "RELEASE_AUTO"), append(values, strconv.FormatBool(*req.Auto))
	}
	if len(keys) == 0 {
		refuse(w, http.StatusBadRequest, "nothing-to-set", "name version, channel or auto with a value")
		return
	}
	if rt.Git == nil {
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", "the commit library is not configured on this API")
		return
	}
	ctx := r.Context()
	var cs kubernetes.Interface
	if req.Version != nil {
		var err error
		if cs, err = rt.clients(); err != nil {
			refuse(w, http.StatusServiceUnavailable, "cluster-unreachable", err.Error())
			return
		}
	}
	regions, err := gitwrite.Regions(ctx, rt.Git, FleetRepo, rt.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return
	}
	if len(regions) == 0 {
		refuse(w, http.StatusConflict, "no-region", "the repository holds no region folder of "+rt.FQDN)
		return
	}
	scope := gitwrite.RegionPlatform(rt.FQDN, []string{"root"}, regions)
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, Summary: "release: set " + strings.Join(keys, ", "), ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	docs := make([]regionDoc, 0, len(regions))
	for _, id := range regions {
		path := "clusters/" + rt.FQDN + "/regions/" + id + "/" + VariablesFile
		content, sha, err := rt.Git.Read(ctx, scope, FleetRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			refuse(w, http.StatusConflict, "region-not-seeded", "region "+id+" holds no "+VariablesFile+": its root is not seeded yet")
			return
		} else if err != nil {
			gitRefuse(w, "read "+path, err)
			return
		}
		docs = append(docs, regionDoc{id: id, path: path, content: content, sha: sha})
	}
	var catalogs []gitwrite.FileChange
	if req.Version != nil {
		var ok bool
		if catalogs, ok = rt.planMove(ctx, w, cs, scope, docs, *req.Version, rollback, change.ChangeID); !ok {
			return
		}
	}
	paths := []string{}
	for _, d := range docs {
		out := d.content
		for i := range keys {
			if out, err = setKitKey(out, keys[i], values[i], change.ChangeID); err != nil {
				refuse(w, http.StatusConflict, "bad-document", d.path+": "+err.Error())
				return
			}
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: d.path, Op: gitwrite.OpUpsert, Content: out, IfMatch: d.sha})
		paths = append(paths, d.path)
	}
	for _, c := range catalogs {
		change.Files = append(change.Files, c)
		paths = append(paths, c.Path)
	}
	res, err := rt.Git.Commit(ctx, change)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if !res.Committed && req.Version != nil {
		// The move was made before: the answer is the commit that made it, the
		// last commit of the catalogue it wrote, not the head of the branch.
		p := "clusters/" + rt.FQDN + "/regions/" + regions[0] + "/" + CatalogFile
		if res.Commit, err = rt.Git.LastCommit(ctx, scope, FleetRepo, p); err != nil {
			gitRefuse(w, "read the last commit of "+p, err)
			return
		}
	}
	if rt.log != nil {
		rt.log.Info("release set by commit", "keys", keys, "values", values, "regions", regions, "commit", res.Commit, "committed", res.Committed)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths})
}

// versionRule answers why version, a release version or a candidate id, may
// not be committed, or the code 0: the release it carries is lower than the
// running release, or that release is unreadable or a candidate.
// A Sovereign installed from Git runs no release, so no version is lower.
func (rt *ReleaseRoute) versionRule(ctx context.Context, cs kubernetes.Interface, version string) (int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	running, err := provisioner.RunningRelease(cs)(ctx)
	switch {
	case err != nil:
		return http.StatusServiceUnavailable, "release-not-read", "the release this Sovereign runs cannot be read, so whether " + version + " is lower is not known: " + err.Error()
	case running == "":
		return 0, "", ""
	case upstream.IsCandidateID(running):
		return http.StatusConflict, "running-candidate", "this Sovereign runs the candidate " + running + ", which no release version is ordered against; nothing was committed"
	case !upstream.IsReleaseVersion(running):
		return http.StatusServiceUnavailable, "release-not-read", fmt.Sprintf("RELEASE_RUNNING_VERSION of the ConfigMap flux-system/sovereign-release is %q, neither a release version nor a candidate id", running)
	case compareRelease(releaseOf(version), running) < 0:
		return http.StatusConflict, "release-older", version + " is lower than the release " + running + " this Sovereign runs, and a release only moves forward; nothing was committed"
	}
	return 0, "", ""
}

// regionDoc is a region's document sovereign-variables as read for the commit.
type regionDoc struct {
	id, path string
	content  []byte
	sha      string
}

// registryGroup is the regions whose documents name one registry address and
// one release path, so its bill of materials is read once, with the login
// region from's cluster holds: the API's own region when it is in the group,
// else the group's first region.
type registryGroup struct {
	addr, scheme, host, repo string
	kitRepo                  string // the kit beside the bill of materials
	publicKey                []byte // the PEM the regions' kits are verified with
	regions                  []string
	from, key, pull          string // the region read from, its SOVEREIGN_REGION_KEY and REGISTRY_PULL_SECRET
	own                      bool   // from is the region of the API's own cluster
	open                     bool   // host is not from's REGISTRY_HOST but an origin registry (CATALOG_URL), which answers without a login
}

// registryLogin is a registry login and the chain its registry is trusted by,
// read for one request and held in memory only: never stored, never logged,
// never in an error text.
type registryLogin struct {
	user, password string
	chain          []byte
}

// closureCopied answers why a region's registry does not hold version, or the
// code 0. Each distinct registry the documents name is read once. The API's
// own cluster holds the login of its own region only (the Job pull-robot of
// bp-harbor writes it under LOCAL_REGISTRY_HOST), so a registry no region of
// that cluster reads is read with the login and chain of a region that reads
// it, from that region's cluster through its follower kubeconfig.
func (rt *ReleaseRoute) closureCopied(ctx context.Context, cs kubernetes.Interface, ownKey string, docs []regionDoc, version string) (int, string, string) {
	var groups []*registryGroup
	for _, d := range docs {
		data, err := documentData(d.content)
		if err != nil {
			return http.StatusConflict, "bad-document", d.path + ": " + err.Error()
		}
		var reg [4]string
		for i, k := range []string{"REGISTRY_SCHEME", "REGISTRY_HOST", "REGISTRY_PATH_RELEASE", regionKeyName} {
			if reg[i] = strings.TrimSpace(data[k]); reg[i] == "" {
				return http.StatusConflict, "bad-document", d.path + " holds no " + k + ", so how region " + d.id + " reads its registry is not known"
			}
		}
		scheme, host, kitRepo, err := splitKit(regionKitURL(data))
		if err != nil {
			return http.StatusConflict, "bad-document", d.path + ": " + err.Error()
		}
		key, err := releaseKey(data)
		if err != nil {
			return http.StatusConflict, "bad-document", d.path + " " + err.Error() + ", so whether region " + d.id + "'s kit is signed cannot be checked"
		}
		repo := bomRepoOf(kitRepo)
		addr := scheme + "://" + host + "/" + repo + " " + string(key)
		i := slices.IndexFunc(groups, func(g *registryGroup) bool { return g.addr == addr })
		if i < 0 {
			groups, i = append(groups, &registryGroup{addr: addr, scheme: scheme, host: host, repo: repo, kitRepo: kitRepo, publicKey: key}), len(groups)
		}
		g := groups[i]
		g.regions = append(g.regions, d.id)
		if g.key == "" || reg[3] == ownKey {
			g.from, g.key, g.own, g.open = d.id, reg[3], reg[3] == ownKey, host != reg[1]
			g.pull = cmp.Or(strings.TrimSpace(data["REGISTRY_PULL_SECRET"]), defaultPullSecret)
		}
	}
	for _, g := range groups {
		login, code, errCode, detail := rt.loginOf(ctx, cs, g)
		if code != 0 {
			return code, errCode, detail
		}
		ok, err := rt.bomPresent(ctx, g.scheme, g.host, g.repo, version, login)
		names := "region " + strings.Join(g.regions, ", region ")
		switch {
		case err != nil && login.user == "":
			return http.StatusBadGateway, "registry-unreadable", fmt.Sprintf("%s: whether %s/%s:%s is copied cannot be read: %v (the Secret %s/%s holds no login for %s in this cluster, so it was read without one)", names, g.host, g.repo, version, err, registryNamespace, g.pull, g.host)
		case err != nil:
			return http.StatusBadGateway, "registry-unreadable", fmt.Sprintf("%s: whether %s/%s:%s is copied cannot be read: %v", names, g.host, g.repo, version, err)
		case !ok:
			return http.StatusConflict, "release-not-copied", fmt.Sprintf("%s: the registry %s holds no %s:%s. release-sync copies the closure of a release before its tag, and this release is not copied there yet; nothing was committed", names, g.host, g.repo, version)
		}
		if err := rt.kitVerified(ctx, g.scheme, g.host, g.kitRepo, version, login, g.publicKey); err != nil {
			return kitRefusal(names, g.host, g.kitRepo, version, err)
		}
	}
	return 0, "", ""
}

// ownRegionKey is SOVEREIGN_REGION_KEY of the API's own cluster, read from the
// ConfigMap its Kustomizations are substituted from.
func ownRegionKey(ctx context.Context, cs kubernetes.Interface) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	cm, err := cs.CoreV1().ConfigMaps(registryNamespace).Get(ctx, regionVariablesName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read the ConfigMap %s/%s: %w", registryNamespace, regionVariablesName, err)
	}
	key := strings.TrimSpace(cm.Data[regionKeyName])
	if key == "" {
		return "", fmt.Errorf("the ConfigMap %s/%s names no %s", registryNamespace, regionVariablesName, regionKeyName)
	}
	return key, nil
}

// loginOf reads the login for g.host and the chain of region g.from's
// cluster. The API's own cluster holds neither before its cutover, so there
// the registry is read without them; any other region's registry is its own
// Harbor, so a missing kubeconfig or login refuses, naming the region. A kit
// at an origin registry (g.open) is read without a login when there is none,
// as first boot read it.
func (rt *ReleaseRoute) loginOf(ctx context.Context, cs kubernetes.Interface, g *registryGroup) (registryLogin, int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	if !g.own {
		var code int
		var errCode, detail string
		if cs, code, errCode, detail = rt.follower(ctx, cs, g.from, g.key, "the login of its registry "+g.host); code != 0 {
			return registryLogin{}, code, errCode, detail
		}
	}
	var data [2]map[string][]byte
	for i, name := range []string{g.pull, registryChainSecret} {
		sec, err := cs.CoreV1().Secrets(registryNamespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			data[i] = sec.Data
		} else if !apierrors.IsNotFound(err) {
			return registryLogin{}, http.StatusBadGateway, "registry-login-unread", fmt.Sprintf("region %s: read the Secret %s/%s: %v", g.from, registryNamespace, name, err)
		}
	}
	var cfg struct {
		Auths map[string]struct{ Username, Password string }
	}
	if raw := data[0][corev1.DockerConfigJsonKey]; len(raw) > 0 && json.Unmarshal(raw, &cfg) != nil {
		return registryLogin{}, http.StatusBadGateway, "registry-login-unread", fmt.Sprintf("region %s: the Secret %s/%s holds no registry configuration", g.from, registryNamespace, g.pull)
	}
	entry := cfg.Auths[g.host]
	if !g.own && !g.open && entry.Username == "" {
		return registryLogin{}, http.StatusBadGateway, "registry-login-missing", fmt.Sprintf("region %s: the Secret %s/%s of its cluster holds no login for %s, the registry it reads releases from; nothing was committed", g.from, registryNamespace, g.pull, g.host)
	}
	chain := data[1][registryChainKey]
	if len(chain) > 0 && !x509.NewCertPool().AppendCertsFromPEM(chain) {
		return registryLogin{}, http.StatusBadGateway, "registry-login-unread", fmt.Sprintf("region %s: the Secret %s/%s holds no PEM certificate in %s", g.from, registryNamespace, registryChainSecret, registryChainKey)
	}
	return registryLogin{user: entry.Username, password: entry.Password, chain: chain}, 0, "", ""
}

// follower is a client of region's cluster, built from its kubeconfig
// <SOVEREIGN_REGION_KEY>.yaml (key) in the Secret the release Job reads too;
// what names what is read there.
func (rt *ReleaseRoute) follower(ctx context.Context, cs kubernetes.Interface, region, key, what string) (kubernetes.Interface, int, string, string) {
	ns := rt.namespace()
	sec, err := cs.CoreV1().Secrets(ns).Get(ctx, secondaryKubeconfigs, metav1.GetOptions{})
	var kubeconfig []byte
	switch {
	case err == nil:
		kubeconfig = sec.Data[key+".yaml"]
	case !apierrors.IsNotFound(err):
		return nil, http.StatusBadGateway, "registry-login-unread", fmt.Sprintf("region %s: read the Secret %s/%s: %v", region, ns, secondaryKubeconfigs, err)
	}
	if len(kubeconfig) == 0 {
		return nil, http.StatusBadGateway, "follower-kubeconfig-missing", fmt.Sprintf("region %s: the Secret %s/%s holds no kubeconfig %s.yaml, so %s cannot be read; nothing was committed", region, ns, secondaryKubeconfigs, key, what)
	}
	fc, err := rt.followerClients(kubeconfig)
	if err != nil {
		return nil, http.StatusBadGateway, "follower-kubeconfig-missing", fmt.Sprintf("region %s: its kubeconfig %s.yaml of the Secret %s/%s builds no client; nothing was committed", region, key, ns, secondaryKubeconfigs)
	}
	return fc, 0, "", ""
}

// kubeconfigClients is followerClients in production. The REST configuration
// comes from helmwatch, the one place of catalyst-api that turns a kubeconfig
// into one; that place drops the certificate authority for its informers, so
// it is put back here from the kubeconfig's own cluster: the client reads a
// registry login, and only from a server that authority vouches for, as the
// cutover Jobs' kubectl does with the same kubeconfigs. A kubeconfig without
// an authority builds no client.
func kubeconfigClients(kubeconfig []byte) (kubernetes.Interface, error) {
	cfg, err := helmwatch.RESTConfigFromKubeconfig(string(kubeconfig))
	if err != nil {
		return nil, err
	}
	// The parse above already refused a kubeconfig whose current context or
	// its cluster is missing, so both lookups find their entry.
	parsed, err := kubeconfigrules.Load(kubeconfig)
	if err != nil {
		return nil, err
	}
	ca := parsed.Clusters[parsed.Contexts[parsed.CurrentContext].Cluster].CertificateAuthorityData
	if len(ca) == 0 {
		return nil, errors.New("the kubeconfig names no certificate authority for its cluster")
	}
	cfg.Insecure = false
	cfg.CAData = ca
	return kubernetes.NewForConfig(cfg)
}

// documentData is the data of the document sovereign-variables.
func documentData(content []byte) (map[string]string, error) {
	var doc struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("not YAML of a ConfigMap: %w", err)
	}
	if doc.APIVersion != "v1" || doc.Kind != "ConfigMap" || doc.Metadata.Name != "sovereign-variables" {
		return nil, errors.New("not the ConfigMap sovereign-variables")
	}
	return doc.Data, nil
}

// compareRelease orders two release versions by semantic-versioning precedence.
func compareRelease(a, b string) int {
	ac, ap, _ := strings.Cut(a, "-")
	bc, bp, _ := strings.Cut(b, "-")
	an, bn := strings.Split(ac, "."), strings.Split(bc, ".")
	for i := range an {
		if c := compareDigits(an[i], bn[i]); c != 0 {
			return c
		}
	}
	switch {
	case ap == "" && bp == "":
		return 0
	case ap == "":
		return 1
	case bp == "":
		return -1
	}
	ai, bi := strings.Split(ap, "."), strings.Split(bp, ".")
	for i := 0; i < len(ai) && i < len(bi); i++ {
		x, y := ai[i], bi[i]
		var c int
		switch xn, yn := allDigits(x), allDigits(y); {
		case xn && yn:
			c = compareDigits(x, y)
		case xn:
			c = -1
		case yn:
			c = 1
		default:
			c = strings.Compare(x, y)
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(ai), len(bi))
}

// compareDigits orders two strings of digits by value, of any length.
func compareDigits(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func allDigits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// A region that has cut over reads its own Harbor, where the project of
// REGISTRY_PATH_RELEASE is private (bp-harbor registry-projects) and the
// certificate comes from the Sovereign's own chain. Its login is the one the
// Job pull-robot of bp-harbor writes for host into the region's pull Secret,
// and the chain the one the cutover flip writes into cutover-harbor-ca; both
// are in that region's own cluster, and neither exists before the cutover.
const (
	registryNamespace   = "flux-system"
	defaultPullSecret   = "ghcr-pull" // the kit's default of REGISTRY_PULL_SECRET
	registryChainSecret = "cutover-harbor-ca"
	registryChainKey    = "ca.crt"
	regionKeyName       = "SOVEREIGN_REGION_KEY"
)

// probeBOM is bomPresent in production: it trusts login's chain beside the
// system roots and asks with login's user when set.
func probeBOM(ctx context.Context, scheme, host, repo, tag string, login registryLogin) (bool, error) {
	roots := rootsWith(login.chain, x509.SystemCertPool)
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()
	p := manifestProbe{client: &http.Client{Timeout: registryCheckDeadline, Transport: tr}, user: login.user, password: login.password}
	return p.present(ctx, scheme, host, repo, tag)
}

// rootsWith is the roots system answers, or none when it fails, and chain.
func rootsWith(chain []byte, system func() (*x509.CertPool, error)) *x509.CertPool {
	roots, err := system()
	if err != nil {
		roots = x509.NewCertPool()
	}
	roots.AppendCertsFromPEM(chain)
	return roots
}

// manifestProbe HEADs /v2/<repo>/manifests/<tag>; on a 401 Bearer challenge it
// asks the realm for a repository:<repo>:pull token, with user when set.
type manifestProbe struct {
	client         *http.Client
	user, password string
}

func (p manifestProbe) present(ctx context.Context, scheme, host, repo, tag string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, registryCheckDeadline)
	defer cancel()
	target := scheme + "://" + host + "/v2/" + repo + "/manifests/" + tag
	code, challenge, err := p.head(ctx, target, "")
	if err != nil {
		return false, err
	}
	if code == http.StatusUnauthorized {
		token, err := p.token(ctx, challenge, repo)
		if err != nil {
			return false, fmt.Errorf("%s: %w", target, err)
		}
		if code, _, err = p.head(ctx, target, token); err != nil {
			return false, err
		}
	}
	switch code {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("%s answered HTTP %d", target, code)
}

func (p manifestProbe) head(ctx context.Context, target, token string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", manifestAccept)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate"), nil
}

func (p manifestProbe) token(ctx context.Context, challenge, repo string) (string, error) {
	realm, params, ok := bearerChallenge(challenge)
	if !ok {
		return "", errors.New("answered HTTP 401 without a Bearer challenge")
	}
	u, err := url.Parse(realm)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("names the token realm %q, not an http or https address", realm)
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+repo+":pull")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	if p.user != "" {
		req.SetBasicAuth(p.user, p.password)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("its token realm answered HTTP %d", resp.StatusCode)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", fmt.Errorf("its token realm answered no token: %w", err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", errors.New("its token realm answered an empty token")
	}
	return t.Token, nil
}
