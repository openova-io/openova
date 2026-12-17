package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

const (
	// custodyPath is the custody bundle the parent handed over: the phase-0
	// files and the release token.
	custodyPath = "catalyst/tofu-phase0-archive"
	// reportPath is where release-call keeps the parent's custody report. It
	// sits below catalyst/tofu/, which the OpenBao policy sovereign-ops lets
	// this Job create and read (platform/openbao/chart/templates/_config.tpl):
	// a path outside it is refused after the parent has released, and the
	// finalise call cannot be repeated.
	reportPath = "catalyst/tofu/parent-report"
	// peerTokenPath is where access-revoke keeps a peer region's re-issued
	// handover-peer token.
	peerTokenPath = "catalyst/tofu/handover-peer/"
)

// parentObjects are the API paths of the parent's bootstrap access, in every
// region.
var parentObjects = []string{
	"/api/v1/namespaces/kube-system/secrets/parent-bootstrap-token",
	"/api/v1/namespaces/kube-system/serviceaccounts/parent-bootstrap",
	"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/parent-bootstrap",
}

// The reverse inventory: a Secret whose namespace/name or key holds one of
// parentMarks carries a credential of the parent (SOV-G06 uses the same marks).
var (
	parentMarks = []string{"dynadot", "pdm-basic-auth", "pdm-basicauth", "pdm_basic_auth", "pool-domain-manager", "parent-mail", "parent-smtp",
		"sovereign-tls-secrets", "powerdns_api_key", "ghcr_pull_token", "parent-bootstrap"}
	// allowedSecrets carry a pull login of the public registry, not a
	// credential of the parent.
	allowedSecrets = map[string]bool{"flux-system/ghcr-pull": true}
)

func parentMark(s string) string {
	for _, m := range parentMarks {
		if strings.Contains(strings.ToLower(s), m) {
			return m
		}
	}
	return ""
}

type releaser struct {
	cfg    config
	d      deps
	kit    kit
	bao    store
	status map[string]string
	red    *redactor
	git    *pivot.Git // made at the first use
}

// accessGit is the bootstrap units ownership-pivot recorded and the root of
// the own region in the repository of the regions, where it committed their
// inputs. The repository is not reached when there is no unit.
func (r *releaser) accessGit(ctx context.Context) (pivot.Git, []string, error) {
	units, err := pivot.BootstrapUnits(r.status)
	if err != nil || len(units) == 0 {
		return pivot.Git{}, nil, err
	}
	if r.git == nil {
		w, token, err := r.d.git(ctx, r.kit.fqdn)
		r.red.add(token)
		if err != nil {
			return pivot.Git{}, nil, err
		}
		g, err := pivot.RegionGit(w, r.kit.fqdn, r.kit.self, r.cfg.repo)
		if err != nil {
			return pivot.Git{}, nil, err
		}
		r.git = &g
	}
	return *r.git, units, nil
}

func (r *releaser) steps() []step {
	return []step{
		{name: "credential-revoke", holds: r.credentialHolds, do: r.credentialRevoke},
		{name: "access-revoke", holds: r.accessHolds, do: r.accessRevoke},
		{name: "release-call", holds: r.releaseHolds, do: r.releaseCall},
		{name: "custody-proof", holds: r.proofHolds, do: r.custodyProof},
	}
}

// ownKey is the Sovereign's own cloud key that ownership-pivot stored.
func (r *releaser) ownKey(ctx context.Context) (map[string]string, error) {
	path := "catalyst/cloud/" + r.kit.provider + "/sovereign"
	rec, err := r.bao.get(ctx, path)
	if err != nil {
		return nil, err
	}
	creds, _ := rec["credentials"].(map[string]interface{})
	own := map[string]string{}
	for k, v := range creds {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			own[k] = strings.TrimSpace(s)
			r.red.add(s)
		}
	}
	if len(own) == 0 {
		return nil, fmt.Errorf("the Sovereign's own cloud key is not in OpenBao at %s: ownership-pivot stores it first", path)
	}
	return own, nil
}

// bootKey is the bootstrap cloud key in the Sovereign, by credential field,
// read under the keys of the bootstrap Secret that the ownership pivot
// recorded from the pack (pivot.BootstrapSecretKeys: one mapping, never a
// copy). It is empty only when the pack declares no bootstrap key; a Secret
// that is gone, or a mapped key that is absent or empty, is an error.
func (r *releaser) bootKey(ctx context.Context) (map[string]string, error) {
	keys, err := pivot.BootstrapSecretKeys(r.status)
	if err != nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: %w", err)
	}
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	ns, name, _ := strings.Cut(r.cfg.bootSecret, "/")
	data, err := r.d.cluster.secretData(ctx, ns, name)
	if err != nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: %w", err)
	}
	if data == nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: the Secret %s does not exist", r.cfg.bootSecret)
	}
	fields := make([]string, 0, len(keys))
	for f := range keys {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	boot := map[string]string{}
	for _, f := range fields {
		v := strings.TrimSpace(data[keys[f]])
		if v == "" {
			return nil, fmt.Errorf("cannot read the bootstrap key: the Secret %s has no value under the key %s (credential field %s)", r.cfg.bootSecret, keys[f], f)
		}
		boot[f] = v
		r.red.add(v)
	}
	return boot, nil
}

func sameKey(a, b map[string]string) bool {
	if len(b) == 0 {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// oldKeyDead probes the cloud with key: true when the cloud rejects it.
func (r *releaser) oldKeyDead(ctx context.Context, key map[string]string) (bool, error) {
	in, err := json.Marshal(map[string]interface{}{"credentials": key})
	if err != nil {
		return false, err
	}
	out, errOut, code, err := r.d.identity.run(ctx, r.cfg.workdir, nil, in, "probe", "--provider", r.kit.provider)
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		var v struct {
			Accepted *bool `json:"accepted"`
		}
		if json.Unmarshal(out, &v) != nil || v.Accepted == nil {
			return false, ops.Transient(errors.New("provider-identity probe answered without a verdict"))
		}
		return !*v.Accepted, nil
	case 3:
		return true, nil
	case 4:
		return false, fmt.Errorf("the provider pack %s cannot probe a key: %s", r.kit.provider, firstLine(errOut))
	default:
		return false, ops.Transient(fmt.Errorf("provider-identity probe exited %d, the key's state is not known: %s", code, firstLine(errOut)))
	}
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return s
}

func (r *releaser) credentialRevoke(ctx context.Context) (string, map[string]string, error) {
	own, err := r.ownKey(ctx)
	if err != nil {
		return "", nil, err
	}
	boot, err := r.bootKey(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(boot) == 0 {
		return "the pack declares no bootstrap key: nothing to revoke", nil, nil
	}
	if r.kit.mode == "minted" && sameKey(own, boot) {
		return "", nil, errors.New("the Sovereign's own cloud key is the bootstrap key: ownership-pivot has not replaced it")
	}
	stages := map[rotation.Stage]rotation.Func{
		rotation.VerifyNew: func(context.Context) (string, error) {
			if r.status["pivot.plan-gate"] != "done" {
				return "", errors.New("ownership-pivot has not passed a plan of sovereign-base with the own key")
			}
			return "a plan of sovereign-base passed with the own key", nil
		},
		rotation.VerifyOldDead: func(ctx context.Context) (string, error) {
			dead, err := r.oldKeyDead(ctx, boot)
			if err != nil {
				return "", err
			}
			if !dead {
				return "", rotation.ErrOldCredentialStillValid
			}
			return "a probe with the bootstrap key is rejected", nil
		},
	}
	if r.kit.mode == "minted" {
		id := boot[r.cfg.keyIDField]
		if id == "" {
			return "", nil, fmt.Errorf("the bootstrap key has no field %s that names the key to revoke", r.cfg.keyIDField)
		}
		stages[rotation.RevokeOld] = func(ctx context.Context) (string, error) { return r.revoke(ctx, own, id) }
	}
	ev, err := rotation.Run(ctx, stages)
	if err != nil {
		return "", nil, err
	}
	return strings.Join(ev, "; "), nil, nil
}

// revoke deletes the key id with the own key as signer.
func (r *releaser) revoke(ctx context.Context, own map[string]string, id string) (string, error) {
	in, err := json.Marshal(map[string]interface{}{"credentials": own, "keyId": id})
	if err != nil {
		return "", err
	}
	_, errOut, code, err := r.d.identity.run(ctx, r.cfg.workdir, nil, in, "revoke", "--provider", r.kit.provider)
	if err != nil {
		return "", err
	}
	switch code {
	case 0:
		return "the bootstrap key is revoked with the own key as signer", nil
	case 4:
		return "", fmt.Errorf("the provider pack %s cannot revoke a key: %s", r.kit.provider, firstLine(errOut))
	default:
		return "", ops.Transient(fmt.Errorf("provider-identity revoke exited %d: %s", code, firstLine(errOut)))
	}
}

func (r *releaser) credentialHolds(ctx context.Context) (bool, string, error) {
	boot, err := r.bootKey(ctx)
	if err != nil {
		return false, "", err
	}
	if len(boot) == 0 {
		return true, "the pack declares no bootstrap key", nil
	}
	dead, err := r.oldKeyDead(ctx, boot)
	if err != nil || dead {
		return dead, "a probe with the bootstrap key is rejected", err
	}
	return false, "the cloud accepts the bootstrap key again", nil
}

// reached is a region reached with the token the Sovereign holds for it.
type reached struct {
	name string
	c    cluster
}

// regions are the own region and every peer reached with its stored
// handover-peer token; missing names the peers with no stored token.
func (r *releaser) regions(ctx context.Context) ([]reached, []region, []string, error) {
	peers, err := r.d.peers(r.kit)
	if err != nil {
		return nil, nil, nil, err
	}
	out := []reached{{name: r.kit.self, c: r.d.cluster}}
	var missing []string
	for _, g := range peers {
		rec, err := r.bao.get(ctx, peerTokenPath+g.name)
		if err != nil {
			return nil, nil, nil, err
		}
		tok, _ := rec["token"].(string)
		if strings.TrimSpace(tok) == "" {
			missing = append(missing, g.name)
			continue
		}
		r.red.add(tok)
		out = append(out, reached{name: g.name, c: g.withToken(tok)})
	}
	return out, peers, missing, nil
}

func (r *releaser) accessRevoke(ctx context.Context) (string, map[string]string, error) {
	_, peers, _, err := r.regions(ctx)
	if err != nil {
		return "", nil, err
	}
	all := []reached{{name: r.kit.self, c: r.d.cluster}}
	var said []string
	for _, g := range peers {
		c, ev, err := r.reissue(ctx, g)
		if err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		all = append(all, reached{name: g.name, c: c})
		said = append(said, ev)
	}
	for _, g := range all {
		for _, p := range parentObjects {
			if err := g.c.remove(ctx, p); err != nil {
				return "", nil, fmt.Errorf("region %s: %w", g.name, err)
			}
		}
	}
	said = append(said, fmt.Sprintf("the parent-bootstrap ServiceAccount, its token and its binding are deleted in %d regions", len(all)))
	// The parent's address list goes with the bootstrap unit's own managed
	// Workspace, so the base Workspace is not re-applied for it.
	g, units, err := r.accessGit(ctx)
	if err != nil {
		return "", nil, err
	}
	ev, err := pivot.EmptyAccess(ctx, g, units)
	if err != nil {
		return "", nil, err
	}
	said = append(said, ev)
	return strings.Join(said, "; "), nil, nil
}

// reissue gives a peer region a new handover-peer token and stores it in the
// own OpenBao. The old kube-system/handover-peer-token is kept: the
// Sovereign's own peer kubeconfigs carry it. A token an earlier run stored
// that still reaches the region is kept.
func (r *releaser) reissue(ctx context.Context, g region) (cluster, string, error) {
	path := peerTokenPath + g.name
	rec, err := r.bao.get(ctx, path)
	if err != nil {
		return nil, "", err
	}
	if tok, _ := rec["token"].(string); strings.TrimSpace(tok) != "" {
		r.red.add(tok)
		c := g.withToken(tok)
		if _, err := c.exists(ctx, "/api/v1/namespaces/kube-system/serviceaccounts/handover-peer"); err == nil {
			return c, "region " + g.name + ": the handover-peer token issued before is in OpenBao", nil
		}
	}
	name := "handover-peer-token-" + r.d.now().UTC().Format("20060102150405")
	body, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/service-account-token",
		"metadata": map[string]interface{}{"name": name, "namespace": "kube-system",
			"annotations": map[string]string{"kubernetes.io/service-account.name": "handover-peer"}},
	})
	if err != nil {
		return nil, "", err
	}
	if err := g.c.create(ctx, "/api/v1/namespaces/kube-system/secrets", body); err != nil {
		return nil, "", err
	}
	tok := ""
	for i := 0; i < 30 && tok == ""; i++ {
		data, err := g.c.secretData(ctx, "kube-system", name)
		if err != nil {
			return nil, "", err
		}
		if tok = data["token"]; tok == "" {
			if err := r.d.sleep(ctx, 2*time.Second); err != nil {
				return nil, "", err
			}
		}
	}
	if tok == "" {
		return nil, "", ops.Transient(fmt.Errorf("the token controller has not filled kube-system/%s", name))
	}
	r.red.add(tok)
	if err := r.bao.put(ctx, path, map[string]interface{}{"token": tok, "secret": name, "storedAt": r.d.now().UTC().Format(time.RFC3339)}); err != nil {
		return nil, "", err
	}
	return g.withToken(tok), "region " + g.name + ": the handover-peer token is re-issued as kube-system/" + name + " and stored in OpenBao", nil
}

// parentAccessLeft names every parent-bootstrap object, every peer with no
// stored token and every bootstrap unit whose committed address list is not
// empty.
func (r *releaser) parentAccessLeft(ctx context.Context) ([]reached, []string, error) {
	regs, _, missing, err := r.regions(ctx)
	if err != nil {
		return nil, nil, err
	}
	g, units, err := r.accessGit(ctx)
	if err != nil {
		return nil, nil, err
	}
	left, err := pivot.AccessLeft(ctx, g, units)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range missing {
		left = append(left, "region "+m+" has no re-issued handover-peer token in OpenBao")
	}
	for _, g := range regs {
		for _, p := range parentObjects {
			ok, err := g.c.exists(ctx, p)
			if err != nil {
				return nil, nil, fmt.Errorf("region %s: %w", g.name, err)
			}
			if ok {
				left = append(left, "region "+g.name+" still has "+p)
			}
		}
	}
	return regs, left, nil
}

func (r *releaser) accessHolds(ctx context.Context) (bool, string, error) {
	_, left, err := r.parentAccessLeft(ctx)
	if err != nil {
		return false, "", err
	}
	if len(left) > 0 {
		return false, strings.Join(left, "; "), nil
	}
	return true, "no parent-bootstrap object is left in any region and no bootstrap unit lists an address of the parent", nil
}

// report is the custody report of the parent, field for field the parent's
// lifecycle.Report (a test holds the two in step). A pointer is nil when its
// field is absent or null, and such a field holds.
type report struct {
	DeploymentID        string            `json:"deploymentId"`
	SovereignFQDN       string            `json:"sovereignFQDN"`
	State               string            `json:"state"`
	Holds               *holds            `json:"holds"`
	CloudAccount        string            `json:"cloudAccount"`
	HandoverCompletedAt string            `json:"handoverCompletedAt"`
	ReleasedAt          string            `json:"releasedAt"`
	GeneratedAt         string            `json:"generatedAt"`
	Found               *[]string         `json:"found"`
	NotKnown            *[]string         `json:"notKnown"`
	Unreadable          map[string]string `json:"unreadable"`
	NothingHeld         *bool             `json:"nothingHeld"`
	Failed              []string          `json:"failed"`
	Error               *string           `json:"error"`
	Detail              string            `json:"detail"`
}

// holds is the parent's lifecycle.Holds, every place a pointer. It is the one
// list of the places a report must show empty: left reads every field of it
// by its JSON name.
type holds struct {
	TofuWorkdir      *bool   `json:"tofuWorkdir"`
	StateFile        *bool   `json:"stateFile"`
	VariablesFile    *bool   `json:"variablesFile"`
	Kubeconfigs      *int    `json:"kubeconfigs"`
	PeerTokens       *int    `json:"peerTokens"`
	OtherFiles       *int    `json:"otherFiles"`
	ClusterClients   *int    `json:"clusterClients"`
	CacheSnapshots   *int    `json:"cacheSnapshots"`
	JobRecords       *int    `json:"jobRecords"`
	CloudCredential  *bool   `json:"cloudCredential"`
	StandingLoops    *int    `json:"standingLoops"`
	ReleaseToken     *bool   `json:"releaseToken"`
	DeploymentRecord *string `json:"deploymentRecord"`
}

// tombstone is the only deploymentRecord of a released Sovereign.
const tombstone = "tombstone"

// held names each place of h that is absent, null or not empty: a flag must
// be false, a count 0 and the record the tombstone.
func (h holds) held() []string {
	var out []string
	v := reflect.ValueOf(h)
	for i := 0; i < v.NumField(); i++ {
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		f := v.Field(i)
		if f.IsNil() {
			out = append(out, "the report does not say what the parent holds at "+name)
			continue
		}
		e := f.Elem()
		empty := false
		switch e.Kind() {
		case reflect.Bool:
			empty = !e.Bool()
		case reflect.Int:
			empty = e.Int() == 0
		case reflect.String:
			empty = e.String() == tombstone
		}
		if !empty {
			out = append(out, "the parent still holds "+name)
		}
	}
	return out
}

// errorCode is the report's error field; empty when it has none.
func (p report) errorCode() string {
	if p.Error == nil {
		return ""
	}
	return *p.Error
}

// left names everything a report does not show released: its state, an error
// field, nothingHeld not true, found or notKnown absent or not empty, a place
// unreadable or not purged, and every hold that is absent, null or not empty.
// An empty answer is a report that says released for every place.
func (p report) left() []string {
	set := map[string]bool{}
	if p.State != "released" {
		set["the report's state is "+strconv.Quote(p.State)+", not released"] = true
	}
	if p.Error != nil {
		set["the report carries the error "+strconv.Quote(*p.Error)] = true
	}
	switch {
	case p.NothingHeld == nil:
		set["the report does not say nothingHeld"] = true
	case !*p.NothingHeld:
		set["the report says nothingHeld false"] = true
	}
	if p.Found == nil {
		set["the report does not list found"] = true
	} else {
		for _, f := range *p.Found {
			set["the parent still holds "+f] = true
		}
	}
	if p.NotKnown == nil {
		set["the report does not list notKnown"] = true
	} else {
		for _, f := range *p.NotKnown {
			set["the parent could not read "+f] = true
		}
	}
	for f := range p.Unreadable {
		set["the parent could not read "+f] = true
	}
	for _, f := range p.Failed {
		set["the parent could not purge "+f] = true
	}
	if p.Holds == nil {
		set["the report lists no holds"] = true
	} else {
		for _, s := range p.Holds.held() {
			set[s] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// releaseCall asks the parent to release the Sovereign. An answer 200 or
// held-after-release used the token (a repeat gets 401), so it is stored
// before it is judged, and a stored one is judged again without a call.
func (r *releaser) releaseCall(ctx context.Context) (string, map[string]string, error) {
	if rep, raw, err := r.storedReport(ctx); err != nil || rep != nil {
		if err != nil {
			return "", nil, err
		}
		return r.judged(*rep, raw)
	}
	rec, err := r.bao.get(ctx, custodyPath)
	if err != nil {
		return "", nil, err
	}
	if rec == nil {
		return "", nil, fmt.Errorf("the custody bundle %s is not in OpenBao: release-call needs its release token", custodyPath)
	}
	if id, _ := rec["deploymentId"].(string); id != r.kit.deploymentID {
		return "", nil, fmt.Errorf("the custody bundle belongs to deployment %q, not %s", id, r.kit.deploymentID)
	}
	tok, _ := rec["releaseToken"].(string)
	if strings.TrimSpace(tok) == "" {
		return "", nil, errors.New("the custody bundle holds no release token")
	}
	r.red.add(tok)
	serial, err := strconv.Atoi(r.status["pivot.stateSerial"])
	if err != nil || serial < 0 || r.status["pivot.stateLineage"] == "" {
		return "", nil, errors.New("ownership-pivot recorded no state serial and lineage")
	}
	body, err := json.Marshal(map[string]interface{}{"stateSerial": serial, "stateLineage": r.status["pivot.stateLineage"],
		"bootstrapAccessRevoked": true, "cloudCredentialRevoked": true})
	if err != nil {
		return "", nil, err
	}
	u := strings.TrimRight(r.kit.parentURL, "/") + "/api/v1/handover/finalise/" + url.PathEscape(r.kit.deploymentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := r.d.http.Do(req)
	if err != nil {
		return "", nil, ops.Transient(fmt.Errorf("the parent did not answer the release call: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", nil, ops.Transient(fmt.Errorf("the parent's answer to the release call: %w", err))
	}
	var rep report
	jsonErr := json.Unmarshal(out, &rep)
	if jsonErr == nil && (resp.StatusCode == http.StatusOK || rep.errorCode() == "held-after-release") {
		for i := 0; ; i++ {
			if err = r.bao.put(ctx, reportPath, map[string]interface{}{"report": string(out), "storedAt": r.d.now().UTC().Format(time.RFC3339)}); err == nil {
				return r.judged(rep, out)
			}
			if i == 4 || r.d.sleep(ctx, 2*time.Second) != nil {
				return "", nil, fmt.Errorf("the parent used the release token, but its custody report cannot be stored (%v): store it by hand at %s as report: %s", err, reportPath, out)
			}
		}
	}
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
		return "", nil, fmt.Errorf("the parent answered the release call without a custody report: %w", jsonErr)
	case code == http.StatusUnauthorized:
		return "", nil, errors.New("the parent refused the release token (HTTP 401) and no answer of it is stored: the token is wrong, or an earlier call used it and its answer was lost, which the parent shows only to an owner session")
	case code == http.StatusConflict:
		return "", nil, fmt.Errorf("the parent does not hold the Sovereign as handed over, or refused a flag (HTTP 409): %s", firstLine(out))
	case code == http.StatusTooManyRequests || code >= 500:
		return "", nil, ops.Transient(fmt.Errorf("the parent has not finished its purge (HTTP %d): the release call runs again", code))
	default:
		return "", nil, fmt.Errorf("the parent refused the release call (HTTP %d): %s", code, firstLine(out))
	}
}

// judged is the verdict on an answer of the parent that used the token.
func (r *releaser) judged(rep report, raw []byte) (string, map[string]string, error) {
	if left := rep.left(); len(left) > 0 {
		return "", nil, fmt.Errorf("the parent used the release token, its report is stored, and %s", strings.Join(left, "; "))
	}
	return "the parent released deployment " + r.kit.deploymentID + "; its custody report sha256:" + digest(raw) + " is stored in OpenBao", nil, nil
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// storedReport is the parent's report release-call stored, and its bytes.
func (r *releaser) storedReport(ctx context.Context) (*report, []byte, error) {
	rec, err := r.bao.get(ctx, reportPath)
	if err != nil {
		return nil, nil, err
	}
	raw, _ := rec["report"].(string)
	if raw == "" {
		return nil, nil, nil
	}
	var rep report
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		return nil, nil, fmt.Errorf("the stored custody report is not JSON: %w", err)
	}
	return &rep, []byte(raw), nil
}

func (r *releaser) releaseHolds(ctx context.Context) (bool, string, error) {
	rep, _, err := r.storedReport(ctx)
	if err != nil || rep == nil {
		return false, "no custody report of the parent is stored", err
	}
	if left := rep.left(); len(left) > 0 {
		return false, strings.Join(left, "; "), nil
	}
	return true, "the parent's released report is stored", nil
}

// strays names every Secret of a region that carries a credential of the
// parent, by its name or by one of its keys.
func strays(regionName string, items []secretItem) []string {
	var out []string
	for _, s := range items {
		id := s.Namespace + "/" + s.Name
		if allowedSecrets[id] {
			continue
		}
		if parentMark(id) != "" {
			out = append(out, "region "+regionName+": Secret "+id+" is a parent credential")
			continue
		}
		for _, k := range s.Keys {
			if parentMark(k) != "" {
				out = append(out, "region "+regionName+": Secret "+id+" carries the parent key "+k)
				break
			}
		}
	}
	return out
}

// custodyProof proves the parent holds nothing, on the Sovereign's own
// reading; only when every condition holds is the custody holder written as
// self. It deletes nothing: the cutover's retry and its internal trigger read
// the custody bundle until the chain is complete, and the egress-block test
// runs after this step. The deletion of the bundle is recorded as owed
// (custodyBundleDeletionOwed) for the chain's end.
func (r *releaser) custodyProof(ctx context.Context) (string, map[string]string, error) {
	var failed []string
	boot, err := r.bootKey(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(boot) > 0 {
		dead, err := r.oldKeyDead(ctx, boot)
		if err != nil {
			return "", nil, err
		}
		if !dead {
			failed = append(failed, "the cloud still accepts the bootstrap key")
		}
	}
	regs, left, err := r.parentAccessLeft(ctx)
	if err != nil {
		return "", nil, err
	}
	failed = append(failed, left...)
	for _, g := range regs {
		items, err := g.c.secrets(ctx)
		if err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		failed = append(failed, strays(g.name, items)...)
	}
	rep, raw, err := r.storedReport(ctx)
	if err != nil {
		return "", nil, err
	}
	switch {
	case rep == nil:
		failed = append(failed, "no custody report of the parent is stored")
	case rep.CloudAccount == "":
		failed = append(failed, "the custody report names no cloud account")
	default:
		failed = append(failed, rep.left()...)
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return "", nil, fmt.Errorf("the custody proof failed: %s", strings.Join(failed, "; "))
	}
	facts := map[string]string{
		"custodyHolder":            "self",
		keyDeletionOwed:            custodyPath,
		"cloudAccount":             rep.CloudAccount,
		"custodyReportDigest":      digest(raw),
		"rotation.lastSucceededAt": r.d.now().UTC().Format(time.RFC3339),
		"rotation.lastError":       "",
	}
	return fmt.Sprintf("the bootstrap key is rejected, no parent access is left in %d regions, no Secret carries a parent credential and the parent's report holds nothing; the custody bundle %s is kept for the steps after this one and its deletion is recorded as owed", len(regs), custodyPath), facts, nil
}

// keyDeletionOwed is the status key that names the custody bundle whose
// deletion is owed once the cutover chain is complete.
const keyDeletionOwed = "custodyBundleDeletionOwed"

func (r *releaser) proofHolds(context.Context) (bool, string, error) {
	if r.status["custodyHolder"] == "self" && r.status[keyDeletionOwed] == custodyPath {
		return true, "the Sovereign holds its own custody; the deletion of the custody bundle is recorded as owed", nil
	}
	return false, "the custody proof has not passed", nil
}
