// Package pivot is the subcommand ownership-pivot of sovereign-ops, part 1 of
// the move of a Sovereign's cloud ownership from its parent into the
// Sovereign. Its five sub-steps, in this order:
//
//	credential-install  the Sovereign's own cloud key, at
//	                    secret/catalyst/cloud/<provider>/sovereign: in mode
//	                    supplied the key it was created with, unless the owner
//	                    wrote another one there; in mode minted a new key of the
//	                    Sovereign's identity
//	state-push          the bootstrap state of the custody bundle, unsplit and
//	                    encrypted, to tofu-state/sovereign-base/terraform.tfstate,
//	                    and the states of each further cloud beside it, at
//	                    tofu-state/sovereign-base-r<n>/terraform.tfstate
//	plan-gate           tofu plan of the bootstrap module at the running revision
//	                    with the own key; a plan that destroys, replaces or
//	                    creates, or is not known, is refused; nothing is applied;
//	                    then the same for each further cloud, on its own state and
//	                    with its own key, which the Sovereign then keeps with the
//	                    variables of that cloud
//	base-inputs         the secret inputs of the base Workspace, once, at
//	                    openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1,
//	                    then each value of the pack's workspaces/cloud-values.yaml
//	                    at each of its reader paths in the store of every region;
//	                    a path that holds the value is skipped, a pack without
//	                    the map writes no cloud value
//	base-commit         the facts, the plain inputs and the pack's base Workspace
//	                    (Observe only), committed to the region's root in Git
//
// The variables of the custody bundle may hold the cloud key or none. No
// sub-step looks for a key there by its value: it puts the own key into the
// variables that carry one, by their names (placeKey), and takes the key a
// further cloud was created with, when its variables hold none, from the
// Secret flux-system/cloud-credentials of that cloud's first region.
//
// Each sub-step writes pivot.<sub-step>: done and its facts into the cutover's
// status ConfigMap in one patch, and a later run skips it while its check
// holds. A failed run is run again as it is: every sub-step starts from what
// it reads, never from what an earlier run meant to do.
//
// No standing token: the run logs in to OpenBao with its own projected service
// account token (role sovereign-ops, audience openbao) and keeps the token it
// gets in memory and in one file of the work folder, which only OpenTofu's key
// provider reads. Every error and evidence line is cut of each credential
// value the run knows.
//
// Where the state is, in which form ("own key" is a data key of the transit
// key tofu-state of the Sovereign's own OpenBao, method aes_gcm, enforced, with
// no unencrypted method), and what happens when the key cannot be read:
//
//	place                         form       key       when the key cannot be read
//	custody bundle in OpenBao     as stored  OpenBao's read only here; the run never writes it
//	work folder (--workdir)       clear      none      must be in memory (tmpfs), else the run refuses before it reads the bundle
//	tree folder (--tree-dir)      no secret  none      may be on a disk: the pack's tree, the providers, and links to and paths of files of the work folder
//	push, OpenTofu to the bucket  encrypted  own key   OpenTofu exits non-zero and sends nothing; the sub-step fails with its sentence
//	object in the bucket          encrypted  own key   nothing is written; an object already there is left as it was
//	plan file in the work folder  encrypted  own key   no plan file; the plan is not known and the gate refuses
//
// The parent's key never encrypts anything here, and nothing is pushed in clear.
package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// The sub-steps, in their order.
const (
	stepCredential = "credential-install" // #nosec G101 -- the name of a sub-step
	stepPush       = "state-push"
	stepPlan       = "plan-gate"
)

// Status keys besides pivot.<sub-step>.
const (
	keyStateSerial    = "pivot.stateSerial"
	keyStateLineage   = "pivot.stateLineage"
	keyStateResources = "pivot.stateResources"
	keyPlanGateAt     = "pivot.planGateAt"
	keyPlanSummary    = "pivot.planSummary"
	keyPlanRevision   = "pivot.planRevision"
	keyPlanSerial     = "pivot.planSerial"
	// KeyPlanKey is the fingerprint of the key the plan ran with. The step
	// parent-release lets go of nothing while the Sovereign holds another one.
	KeyPlanKey = "pivot.planKey"
)

// KeyBootstrapSecretKeys is the status key under which a run records, as JSON,
// the key of the bootstrap Secret that holds each credential field of the
// pack's profile (packSecretKeys). The release step parent-release reads the
// bootstrap key through this record (BootstrapSecretKeys): one mapping, never
// a copy of it.
const KeyBootstrapSecretKeys = "pivot.bootstrapSecretKeys" // #nosec G101 -- the name of a status key

// BootstrapSecretKeys reads, from the data of the status ConfigMap, the mapping
// a run recorded under KeyBootstrapSecretKeys: credential field of the pack's
// profile to key of the bootstrap Secret. An empty mapping is a pack that
// declares no bootstrap key; no record, or a record that is not such a
// mapping, is an error.
func BootstrapSecretKeys(status map[string]string) (map[string]string, error) {
	raw := status[KeyBootstrapSecretKeys]
	if raw == "" {
		return nil, fmt.Errorf("the status holds no %s: the ownership pivot has not recorded the keys of the bootstrap Secret", KeyBootstrapSecretKeys)
	}
	var keys map[string]string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil || keys == nil {
		return nil, fmt.Errorf("the status's %s is not a mapping of credential field to Secret key: %q", KeyBootstrapSecretKeys, raw)
	}
	for field, key := range keys {
		if field == "" || key == "" {
			return nil, fmt.Errorf("the status's %s maps an empty credential field or Secret key: %q", KeyBootstrapSecretKeys, raw)
		}
	}
	return keys, nil
}

// KeyBootstrapUnits is the status key under which state-push records, as a
// JSON list, the bootstrap units of the pack whose states it moved beside the
// base state. The release step parent-release reads it (BootstrapUnits) to
// empty each unit's address list.
const KeyBootstrapUnits = "pivot.bootstrapUnits"

// BootstrapUnits reads, from the data of the status ConfigMap, the list of
// bootstrap units state-push recorded under KeyBootstrapUnits. An empty list
// is a pack without a unit; no record, or a record that is not a list of unit
// names, is an error.
func BootstrapUnits(status map[string]string) ([]string, error) {
	raw := status[KeyBootstrapUnits]
	if raw == "" {
		return nil, fmt.Errorf("the status holds no %s: state-push has not recorded the bootstrap units it moved", KeyBootstrapUnits)
	}
	var units []string
	if err := json.Unmarshal([]byte(raw), &units); err != nil || units == nil {
		return nil, fmt.Errorf("the status's %s is not a list of bootstrap units: %q", KeyBootstrapUnits, raw)
	}
	for _, u := range units {
		if !packName.MatchString(u) || u == baseName {
			return nil, fmt.Errorf("the status's %s lists %q, which is no bootstrap unit: %q", KeyBootstrapUnits, u, raw)
		}
	}
	return units, nil
}

// KeyBringUpReaders is the status key under which a run records, as JSON, the
// pack's bring-up readers (bringup.File of the fetched tree): each Secret a
// bring-up release renders from the bootstrap Secret. parent-release reads
// them through BringUpReaders to wait for them before it revokes the
// bootstrap key: one list, never a copy. [] is a pack without a reader.
const KeyBringUpReaders = "pivot.bringUpReaders"

// BringUpReaders reads the list a run recorded under KeyBringUpReaders; no
// record, or one that is not such a list, is an error.
func BringUpReaders(status map[string]string) ([]bringup.Reader, error) {
	raw, ok := status[KeyBringUpReaders]
	if !ok || raw == "" {
		return nil, fmt.Errorf("the status holds no %s: the ownership pivot has not recorded the pack's bring-up readers", KeyBringUpReaders)
	}
	if raw == "[]" {
		return nil, nil
	}
	readers, err := bringup.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("the status's %s: %w", KeyBringUpReaders, err)
	}
	return readers, nil
}

// KeyObjectStorageFields is the status key under which a run records, as JSON,
// which credential fields of the pack's profile are the key pair of the
// Sovereign's object storage (packObjectStorageFields). parent-release reads it
// through ObjectStorageFields. {} is a pack whose object storage has a key pair
// of its own, which no step that replaces the cloud key replaces.
const KeyObjectStorageFields = "pivot.objectStorageFields"

// ObjectStorageFields reads the record a run made under KeyObjectStorageFields:
// bringup.StorageAccessKey and bringup.StorageSecretKey to credential field. No
// record, or one that is not such a mapping, is an error.
func ObjectStorageFields(status map[string]string) (map[string]string, error) {
	raw := status[KeyObjectStorageFields]
	if raw == "" {
		return nil, fmt.Errorf("the status holds no %s: the ownership pivot has not recorded which key the object storage holds", KeyObjectStorageFields)
	}
	var fields map[string]string
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil ||
		len(fields) != 0 && (len(fields) != 2 || fields[bringup.StorageAccessKey] == "" || fields[bringup.StorageSecretKey] == "") {
		return nil, fmt.Errorf("the status's %s does not map the object storage's key pair to credential fields: %q", KeyObjectStorageFields, raw)
	}
	return fields, nil
}

// ObjectStoragePair is the key pair of the object storage that the credential
// creds holds under fields; nil when the pack's object storage has a pair of
// its own, or creds is a key without the pair.
func ObjectStoragePair(fields, creds map[string]string) map[string]string {
	pair := map[string]string{}
	for part, f := range fields {
		if creds[f] == "" {
			return nil
		}
		pair[part] = creds[f]
	}
	if len(pair) == 0 {
		return nil
	}
	return pair
}

// recordStorageFields records, under KeyObjectStorageFields, the fields the
// pack folder dir names, unless the status holds that record already.
func recordStorageFields(ctx context.Context, c cluster, cfg config, status map[string]string, dir, provider string) error {
	fields, err := packObjectStorageFields(dir, provider)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if status[KeyObjectStorageFields] == string(raw) {
		return nil
	}
	if err := c.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{KeyObjectStorageFields: string(raw)}); err != nil {
		return fmt.Errorf("record the fields of the object storage's key pair in the status ConfigMap %s/%s: %w", cfg.statusNS, cfg.statusName, err)
	}
	status[KeyObjectStorageFields] = string(raw)
	return nil
}

// BootRecordPath is where the bootstrap key is recorded in the Sovereign's
// own store, as {credentials, state: stored}, before the bootstrap Secret is
// written with another key: from then on the steps read the bootstrap key
// there, as the Secret no longer holds it.
func BootRecordPath(provider string) string { return "catalyst/cloud/" + provider + "/bootstrap" }

// recordReaders records the pack's bring-up readers under KeyBringUpReaders
// unless the status holds that record already. A pack that declares a
// bootstrap key must have the list, as `readers: []` when no driver reads the
// key.
func recordReaders(ctx context.Context, c cluster, cfg config, status, keys map[string]string, dir string) error {
	readers, found, err := bringup.Load(dir)
	if err != nil {
		return err
	}
	raw := "[]"
	switch {
	case found:
		if raw, err = bringup.Encode(readers); err != nil {
			return err
		}
	case len(keys) > 0:
		return fmt.Errorf("the pack declares a bootstrap key and lists no bring-up reader in %s: the drivers that read the bootstrap Secret would keep the key the hand-over revokes", bringup.File)
	}
	if status[KeyBringUpReaders] == raw {
		return nil
	}
	if err := c.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{KeyBringUpReaders: raw}); err != nil {
		return fmt.Errorf("record the pack's bring-up readers in the status ConfigMap %s/%s: %w", cfg.statusNS, cfg.statusName, err)
	}
	status[KeyBringUpReaders] = raw
	return nil
}

// bootFromRecord takes the bootstrap key from its record in the store when
// one exists: once a hand-over or a rotation wrote another key into the
// bootstrap Secret, the Secret no longer holds the bootstrap key, and a run
// that took it from there would count the own key as the bootstrap key.
// It reads with the run's first login, before the first sub-step.
func (p *pivot) bootFromRecord(ctx context.Context) error {
	path := BootRecordPath(p.kit.provider)
	rec, err := p.kv.get(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	creds, _ := rec["credentials"].(map[string]interface{})
	if len(creds) == 0 {
		return nil
	}
	boot := map[string]string{}
	for k := range p.boot {
		s, _ := creds[k].(string)
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("the bootstrap key recorded at %s/%s has no credential %s", kvMount, path, k)
		}
		boot[k] = strings.TrimSpace(s)
	}
	p.boot = boot
	p.red.add(values(boot)...)
	return nil
}

// recordBootKeys records keys under KeyBootstrapSecretKeys unless the status
// holds that record already.
func recordBootKeys(ctx context.Context, c cluster, cfg config, status, keys map[string]string) error {
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	if status[KeyBootstrapSecretKeys] == string(raw) {
		return nil
	}
	if err := c.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{KeyBootstrapSecretKeys: string(raw)}); err != nil {
		return fmt.Errorf("record the keys of the bootstrap Secret in the status ConfigMap %s/%s: %w", cfg.statusNS, cfg.statusName, err)
	}
	status[KeyBootstrapSecretKeys] = string(raw)
	return nil
}

// defaultRepoURL is the default of GITOPS_REPO_URL (contract C5).
const defaultRepoURL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"

// config holds the flags of a run.
type config struct {
	statusNS, statusName string
	workdir              string
	treeDir              string // where the pack's tree and its providers go; empty: the work folder
	baoAddr, baoRole     string
	caFile, peerCAFile   string // the listener CA of the own region, and the one of each peer
	jwtFile              string
	bucketCreds          string
	bootstrapCreds       string
	bucketSecret         string // namespace/name of the bucket's key pair; replaces bucketCreds
	bootstrapSecret      string // namespace/name of the bootstrap cloud key; replaces bootstrapCreds
	cliConfig            string
	gitURL               string // the in-cluster Gitea
	repo                 string // owner/name of the regions' repository
	gitTokenSecret       string // namespace/name/key of the Gitea token
	backend              string // replaces the s3 back end of the bucket; tests only
	anyDisk              bool   // lets the work folder be on a disk; tests only
	registryLogin        string // the docker configuration with the login of the own registry
	kubeconfigDir        string // the peer regions' kubeconfigs, one <region>.yaml each
}

// deps are what a run talks to.
type deps struct {
	cluster  cluster
	login    func(ctx context.Context) (store, string, error)
	tofu     runner
	identity runner
	// identityBin is the binary of identity, which lookPath finds on PATH.
	identityBin string
	lookPath    func(file string) (string, error)
	now         func() time.Time
	// git makes the Git writer of the Sovereign and returns its token.
	git func(ctx context.Context, fqdn string) (gitwrite.Writer, string, error)
	// peer logs in to the OpenBao of the peer region id with the own one.
	peer func(ctx context.Context, own store, self, id string) (store, string, error)
	// leases holds the Lease one rotation of the cloud key holds at a time.
	leases leases
	// bringUp reaches the API of every region of k, the own one first, for
	// the bootstrap Secret and its bring-up readers; own is the own store,
	// which holds the peers' re-issued tokens. Beside an error of type
	// bringup.Unreached stand the regions it did reach.
	bringUp func(ctx context.Context, own store, k kit) ([]bringup.Region, error)
}

// usage is the error of a run with wrong flags.
const usage = "usage: ownership-pivot [--status-configmap <name>] [--workdir <dir>] [--tree-dir <dir>] [--openbao-addr <url>] [--openbao-ca-file <file>] [--openbao-peer-ca-file <file>] [--openbao-role <role>] [--openbao-jwt <file>] [--bucket-credentials <dir>] [--bootstrap-credentials <dir>] [--bucket-credentials-secret <namespace/name>] [--bootstrap-credentials-secret <namespace/name>] [--tofu-cli-config <file>] [--git-url <url>] [--repo <owner/name>] [--git-token-secret <namespace/name/key>] [--registry-login <file>] [--kubeconfig-dir <dir>] [--tofu <bin>] [--provider-identity <bin>]"

// Main parses the flags of ownership-pivot and runs it in the Pod's cluster.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg := config{}
	fs, tofu, identity := flags(&cfg, stderr)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return nil, errors.New(usage)
	}
	c, ns, err := inCluster()
	if err != nil {
		return nil, err
	}
	cfg.statusNS = ns
	d := wire(cfg, c, storetls.New(30*time.Second, cfg.caFile, cfg.peerCAFile), *tofu, *identity)
	d.bringUp = peerAPIs(c, cfg.kubeconfigDir)
	return run(ctx, cfg, d)
}

// peerAPIs reaches the API of every region of k, the own one first: a peer
// region through its kubeconfig of dir, with the token the Sovereign stored
// for it once the hand-over re-issued it. Beside an error of type
// bringup.Unreached it returns the regions it did reach.
func peerAPIs(c *apiServer, dir string) func(ctx context.Context, own store, k kit) ([]bringup.Region, error) {
	return func(ctx context.Context, own store, k kit) ([]bringup.Region, error) {
		out := []bringup.Region{{Name: k.self, API: c}}
		ids := regions.Peers(k.self, k.regions)
		peers, err := bringup.Peers(dir, ids)
		missed := bringup.Unreached{}
		if err != nil && !errors.As(err, &missed) {
			return nil, err
		}
		for _, id := range ids {
			if missed[id] != nil {
				continue
			}
			h := peers[id]
			rec, err := own.get(ctx, peerTokenPath+id)
			if err != nil {
				return nil, fmt.Errorf("read %s/%s%s: %w", kvMount, peerTokenPath, id, err)
			}
			if tok, _ := rec["token"].(string); strings.TrimSpace(tok) != "" {
				h = h.WithToken(tok)
			}
			out = append(out, bringup.Region{Name: id, API: h})
		}
		if len(missed) > 0 {
			return out, missed
		}
		return out, nil
	}
}

// peerAddr is the address of the OpenBao Service of the peer region id, with
// the scheme and the port of own, the address of the own region's OpenBao:
// every region runs the same listener stage.
func peerAddr(own, id string) string {
	scheme, port := "https", "8202"
	if u, err := url.Parse(own); err == nil {
		if u.Scheme == "http" {
			scheme, port = "http", "8200"
		}
		if u.Port() != "" {
			port = u.Port()
		}
	}
	return scheme + "://openbao-" + id + ".openbao.svc.cluster.local:" + port
}

// tofuCA is the CA OpenTofu's openbao key provider trusts (BAO_CACERT): the
// listener CA when the store is dialled over https, else none.
func tofuCA(cfg config) string {
	if strings.HasPrefix(cfg.baoAddr, "https://") {
		return cfg.caFile
	}
	return ""
}

// wire is what a run in the Pod's cluster talks to: the API server c, the
// OpenBao of each region and the Gitea, over hc, and the two binaries.
func wire(cfg config, c cluster, hc *http.Client, tofu, identity string) deps {
	return deps{
		cluster: c,
		login: func(ctx context.Context) (store, string, error) {
			return baoLogin(ctx, hc, cfg.baoAddr, cfg.baoRole, cfg.jwtFile)
		},
		tofu:        execRunner{bin: tofu, cliConfig: cfg.cliConfig, baoCA: tofuCA(cfg)},
		identity:    execRunner{bin: identity},
		identityBin: identity,
		lookPath:    exec.LookPath,
		now:         time.Now,
		git: func(ctx context.Context, fqdn string) (gitwrite.Writer, string, error) {
			sns, name, key, err := secretRef(cfg.gitTokenSecret)
			if err != nil {
				return nil, "", err
			}
			token, err := c.secret(ctx, sns, name, key)
			if err != nil {
				return nil, "", fmt.Errorf("read the Gitea token: %w", err)
			}
			w, err := gitwrite.New(gitwrite.Config{BaseURL: cfg.gitURL, Tokens: gitwrite.SharedTokenSource(token), RobotDomain: "robots." + fqdn})
			return w, token, err
		},
		peer: func(ctx context.Context, own store, self, id string) (store, string, error) {
			return baoPeer(ctx, hc, own, self, peerAddr(cfg.baoAddr, id))
		},
	}
}

// secretRef splits namespace/name/key.
func secretRef(s string) (ns, name, key string, err error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 || !packName.MatchString(parts[0]) || !packName.MatchString(parts[1]) || !safe.MatchString(parts[2]) {
		return "", "", "", fmt.Errorf("--git-token-secret %q is not namespace/name/key", s)
	}
	return parts[0], parts[1], parts[2], nil
}

// flags are the flags of ownership-pivot, into cfg; it returns the flag set
// and the two binaries.
func flags(cfg *config, stderr io.Writer) (*flag.FlagSet, *string, *string) {
	fs := flag.NewFlagSet("ownership-pivot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.statusName, "status-configmap", "self-sovereign-cutover-status", "the cutover's status ConfigMap, in the Pod's namespace")
	fs.StringVar(&cfg.workdir, "workdir", "/work", "the work folder, an emptyDir of medium Memory")
	fs.StringVar(&cfg.treeDir, "tree-dir", "", "the folder of the pack's tree and of the OpenTofu providers a run installs (some 900 MiB), which hold no credential: an emptyDir on the disk; empty is the work folder")
	fs.StringVar(&cfg.baoAddr, "openbao-addr", "https://openbao.openbao.svc.cluster.local:8202", "the address of the Sovereign's OpenBao")
	fs.StringVar(&cfg.caFile, "openbao-ca-file", storetls.DefaultCAFile, "the listener CA of the Sovereign's OpenBao (ConfigMap openbao-listener-ca), trusted over https")
	fs.StringVar(&cfg.peerCAFile, "openbao-peer-ca-file", storetls.DefaultPeerCAFile, "the listener CA of each peer region (ConfigMap openbao-listener-peer-ca), trusted when present")
	fs.StringVar(&cfg.baoRole, "openbao-role", "sovereign-ops", "the Kubernetes auth role")
	fs.StringVar(&cfg.jwtFile, "openbao-jwt", "/var/run/secrets/openbao/token", "the projected service account token of audience openbao")
	fs.StringVar(&cfg.bucketCreds, "bucket-credentials", "/var/run/secrets/openova/object-storage", "the folder of the bucket's key pair (files access-key and secret-key)")
	fs.StringVar(&cfg.bootstrapCreds, "bootstrap-credentials", "/var/run/secrets/openova/bootstrap-credential", "the folder of the bootstrap cloud key, one file per credential key of the pack")
	fs.StringVar(&cfg.bucketSecret, "bucket-credentials-secret", "", "the Secret of the bucket's key pair (keys s3-access-key and s3-secret-key), namespace/name, read through the API server instead of the folder")
	fs.StringVar(&cfg.bootstrapSecret, "bootstrap-credentials-secret", "", "the Secret of the bootstrap cloud key (the pack's keys of cloud-credentials), namespace/name, read through the API server instead of the folder")
	fs.StringVar(&cfg.cliConfig, "tofu-cli-config", "", "the OpenTofu CLI configuration (the provider mirror); required once the Sovereign consumes its own registry")
	fs.StringVar(&cfg.gitURL, "git-url", "http://gitea-http.gitea.svc.cluster.local:3000", "the in-cluster Gitea the base Workspace is committed to and the pack's tree is fetched from, with the login of --git-token-secret")
	fs.StringVar(&cfg.repo, "repo", "openova/sovereign-regions", "the repository of the regions, owner/name")
	fs.StringVar(&cfg.gitTokenSecret, "git-token-secret", "catalyst-system/catalyst-gitea-token/token", "the Gitea token, namespace/name/key of a Secret")
	fs.StringVar(&cfg.kubeconfigDir, "kubeconfig-dir", "/secondary-kubeconfigs", "the folder of the peer regions' kubeconfigs, one <region>.yaml each, through which a run reaches each peer's Secrets")
	fs.StringVar(&cfg.registryLogin, "registry-login", "/etc/opentofu/oci/config.json", "the docker configuration (the Secret ghcr-pull) that holds the Sovereign's login of its own registry, which the base inputs carry for every new machine")
	tofu := fs.String("tofu", "tofu", "the OpenTofu binary")
	identity := fs.String("provider-identity", "provider-identity", "the provider-identity binary")
	return fs, tofu, identity
}

// kit holds the kit keys a run reads.
type kit struct {
	provider, deploymentID, fqdn, mode string
	sharedMark, sharedFor              string // whether something else uses the key of creation, and the fingerprint of the key that is said of
	bucket, endpoint, region           string
	stateSecret                        string // the copy of the state's own key pair; empty where the platform has one key pair
	repoURL, revision                  string
	self                               string            // the own region; empty when the kit has none
	regions                            []string          // the regions of the Sovereign
	providers                          map[string]string // the provider of each region, as SOVEREIGN_REGIONS_JSON names it
}

// kitKeys are the keys a run reads of each ConfigMap of flux-system
// (GITOPS_REPO_URL has a default), and safe is the form each value must
// have: they are written into OpenTofu files, so no quote, backslash or
// template sequence.
var kitKeys = map[string][]string{
	"sovereign-variables": {"PROVIDER", "SOVEREIGN_DEPLOYMENT_ID", "SOVEREIGN_FQDN", "CLOUD_CREDENTIAL_MODE",
		"OBJECT_STORAGE_BUCKET", "OBJECT_STORAGE_ENDPOINT", "OBJECT_STORAGE_REGION", "GITOPS_REPO_URL"},
	"sovereign-release": {"GITOPS_REVISION"},
}

var (
	safe     = regexp.MustCompile(`^[A-Za-z0-9._:/@+=,~-]+$`)
	packName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

func readKit(ctx context.Context, c cluster) (kit, error) {
	vals := map[string]string{}
	var self, regionsJSON, sharedMark, sharedFor, stateBucket, stateSecret string
	for _, name := range []string{"sovereign-variables", "sovereign-release"} {
		m, err := c.configMap(ctx, "flux-system", name)
		if err != nil {
			return kit{}, fmt.Errorf("read ConfigMap flux-system/%s: %w", name, err)
		}
		if m == nil {
			return kit{}, fmt.Errorf("ConfigMap flux-system/%s does not exist", name)
		}
		if name == "sovereign-variables" {
			self, regionsJSON = m["SOVEREIGN_REGION_CANONICAL_LABEL"], m["SOVEREIGN_REGIONS_JSON"]
			// A kit of an older release has neither: the key counts as shared.
			sharedMark, sharedFor = m["CLOUD_CREDENTIAL_SHARED"], m["CLOUD_CREDENTIAL_FINGERPRINT"]
			stateBucket, stateSecret = m["STATE_BACKEND_BUCKET"], m["STATE_BACKEND_SECRET"]
		}
		if m["GITOPS_REPO_URL"] == "" {
			m["GITOPS_REPO_URL"] = defaultRepoURL
		}
		for _, key := range kitKeys[name] {
			if vals[key] = m[key]; vals[key] == "" {
				return kit{}, fmt.Errorf("ConfigMap flux-system/%s has no value %s", name, key)
			}
			if !safe.MatchString(vals[key]) {
				return kit{}, fmt.Errorf("the value %s of ConfigMap flux-system/%s holds a character a run does not write into an OpenTofu file", key, name)
			}
		}
	}
	k := kit{provider: vals["PROVIDER"], deploymentID: vals["SOVEREIGN_DEPLOYMENT_ID"], fqdn: vals["SOVEREIGN_FQDN"], mode: vals["CLOUD_CREDENTIAL_MODE"],
		sharedMark: sharedMark, sharedFor: sharedFor,
		bucket: vals["OBJECT_STORAGE_BUCKET"], endpoint: vals["OBJECT_STORAGE_ENDPOINT"], region: vals["OBJECT_STORAGE_REGION"],
		repoURL: vals["GITOPS_REPO_URL"], revision: vals["GITOPS_REVISION"]}
	// A pack whose platform store is the kit's own names the bucket and the key
	// pair of the state (INF-646). The Workspaces' back end reads the same two.
	if (stateBucket == "") != (stateSecret == "") {
		return kit{}, errors.New("ConfigMap flux-system/sovereign-variables names one of STATE_BACKEND_BUCKET and STATE_BACKEND_SECRET; they go together")
	}
	if stateSecret != "" {
		if !packName.MatchString(stateBucket) || !packName.MatchString(stateSecret) {
			return kit{}, errors.New("STATE_BACKEND_BUCKET or STATE_BACKEND_SECRET is not the name of a bucket or a Secret")
		}
		k.bucket, k.stateSecret = stateBucket, stateSecret
	}
	if !packName.MatchString(k.provider) {
		return kit{}, fmt.Errorf("PROVIDER %q is not the name of a provider pack", k.provider)
	}
	if k.mode != "minted" && k.mode != "supplied" {
		return kit{}, fmt.Errorf("CLOUD_CREDENTIAL_MODE is %q; it is minted or supplied", k.mode)
	}
	reg, err := regions.Parse(regionsJSON)
	if err != nil {
		return kit{}, fmt.Errorf("SOVEREIGN_REGIONS_JSON: %w", err)
	}
	k.self, k.regions = self, reg.IDs()
	for _, id := range append([]string{self}, k.regions...) {
		if id != "" && !packName.MatchString(id) {
			return kit{}, fmt.Errorf("the region %q is not the name of a region", id)
		}
	}
	if k.providers, err = RegionProviders(regionsJSON); err != nil {
		return kit{}, fmt.Errorf("SOVEREIGN_REGIONS_JSON: %w", err)
	}
	if p := k.providers[self]; p != "" && p != k.provider {
		return kit{}, fmt.Errorf("SOVEREIGN_REGIONS_JSON names provider %s for the own region %s, PROVIDER is %s", p, self, k.provider)
	}
	return k, nil
}

// pivot is one run.
type pivot struct {
	cfg        config
	d          deps
	kit        kit
	status     map[string]string
	kv         store
	red        *redactor
	work       string
	trees      string // the folder of the pack's tree: work, or a folder below --tree-dir
	boot       map[string]string
	bucket     map[string]string
	own        map[string]string // the own cloud key, once credential-install holds
	custody    map[string][]byte // the files of the custody bundle, read once per run
	stateReady map[string]bool   // the state folders configured, by folder
	gitFile    string            // the Gitea login's file, once written
	treeReady  bool              // the tree of the revision is fetched
	base       *baseVars         // the base Workspace's inputs, once computed
	git        gitwrite.Writer   // the Git writer, once made
	token      string            // the Git writer's token, once made
}

// env is the environment of every program a run starts, besides PATH: the
// run's folder as HOME, a folder of it as TMPDIR, so that no program writes
// a temporary file to a disk, the one folder OpenTofu unpacks each provider
// into, and, once gitLogin wrote it, git's credential helper, which reads the
// Gitea's login from a file. It holds paths only.
func (p *pivot) env() []string {
	env := []string{"HOME=" + p.work, "TMPDIR=" + filepath.Join(p.work, "tmp"), "TF_PLUGIN_CACHE_DIR=" + p.providers()}
	if p.gitFile != "" {
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=store --file="+p.gitFile)
	}
	return env
}

// providers is the folder of the providers of every state and plan of a run.
// Each OpenTofu folder holds links to it: a state names the providers of its
// resources, so without it each state folder would unpack them into memory.
func (p *pivot) providers() string { return filepath.Join(p.trees, "providers") }

// step is one sub-step: holds tells whether a sub-step marked done still
// stands, do runs it and returns its evidence and status facts.
type step struct {
	name  string
	holds func(ctx context.Context) (bool, string, error)
	do    func(ctx context.Context) (string, map[string]string, error)
}

func run(ctx context.Context, cfg config, d deps) (evidence []string, err error) {
	red := &redactor{}
	defer func() {
		for i := range evidence {
			evidence[i] = red.clean(evidence[i])
		}
		err = red.error(err)
	}()
	p, cleanup, err := openRun(ctx, cfg, d, red)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	k, status := p.kit, p.status
	// It runs before the values are cut out of the error, which drops the
	// error's kind.
	defer func() {
		evidence, err = ownerwait.Record(ctx, evidence, err, ownerwait.Patch(status, err), red.clean,
			func(patch map[string]string) error {
				return d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, patch)
			})
	}()
	// From a Secret, the keys of the bootstrap cloud key are the ones the
	// pack's own module writes there: the run reads them from the pack of the
	// tree it fetches, the tree the plan gate runs.
	var bootKeys map[string]string
	var dir string
	if cfg.bootstrapSecret != "" {
		if dir, err = p.fetchTree(ctx); err != nil {
			return nil, fmt.Errorf("read the bootstrap cloud key: %w", err)
		}
		if bootKeys, err = packSecretKeys(dir, k.provider); err != nil {
			return nil, fmt.Errorf("read the bootstrap cloud key: %w", err)
		}
	}
	if p.boot, err = readCreds(ctx, d.cluster, "bootstrap-credentials-secret", cfg.bootstrapSecret, cfg.bootstrapCreds, bootKeys, nil); err != nil {
		return nil, fmt.Errorf("read the bootstrap cloud key: %w", err)
	}
	red.add(values(p.boot)...)
	if bootKeys != nil {
		if err := recordBootKeys(ctx, d.cluster, cfg, status, bootKeys); err != nil {
			return nil, err
		}
		if err := recordReaders(ctx, d.cluster, cfg, status, bootKeys, dir); err != nil {
			return nil, err
		}
		if err := recordStorageFields(ctx, d.cluster, cfg, status, dir, k.provider); err != nil {
			return nil, err
		}
	}
	for i, s := range p.steps() {
		// A token per sub-step: the role's tokens live 15 minutes, and a plan
		// may take longer than the sub-steps before it.
		if err := p.logIn(ctx); err != nil {
			return evidence, fmt.Errorf("%s: %w", s.name, err)
		}
		if i == 0 {
			if err := p.bootFromRecord(ctx); err != nil {
				return evidence, fmt.Errorf("read the bootstrap cloud key: %w", err)
			}
			if status[subKey(stepPlan)] != "done" {
				if err := p.archiveKeys(ctx); err != nil {
					return evidence, fmt.Errorf("read the cloud keys of the custody bundle: %w", err)
				}
			}
		}
		if status[subKey(s.name)] == "done" {
			ok, why, err := s.holds(ctx)
			if err != nil {
				return evidence, fmt.Errorf("%s: check the step done before: %w", s.name, err)
			}
			if ok {
				evidence = append(evidence, s.name+": done before; "+why)
				continue
			}
			// The mark goes before the step runs again, so the status never
			// says done of a step whose check does not hold.
			if err := d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{subKey(s.name): ""}); err != nil {
				return evidence, fmt.Errorf("%s: write the status ConfigMap %s/%s: %w", s.name, cfg.statusNS, cfg.statusName, err)
			}
			status[subKey(s.name)] = ""
			evidence = append(evidence, s.name+": done before, but "+why+"; it runs again")
		}
		ev, facts, err := s.do(ctx)
		if err != nil {
			return evidence, fmt.Errorf("%s: %w", s.name, err)
		}
		facts[subKey(s.name)] = "done"
		if err := d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, facts); err != nil {
			return evidence, fmt.Errorf("%s: write the status ConfigMap %s/%s: %w", s.name, cfg.statusNS, cfg.statusName, err)
		}
		for key, v := range facts {
			status[key] = v
		}
		evidence = append(evidence, s.name+": "+ev)
	}
	return evidence, nil
}

// openRun reads what every run of the package needs before it changes
// anything: the status ConfigMap, the kit and the bucket's key pair, which it
// writes into the run's folder in memory. It returns the run and the function
// that removes that folder.
func openRun(ctx context.Context, cfg config, d deps, red *redactor) (*pivot, func(), error) {
	status, err := d.cluster.configMap(ctx, cfg.statusNS, cfg.statusName)
	if err != nil {
		return nil, nil, fmt.Errorf("read the status ConfigMap %s/%s: %w", cfg.statusNS, cfg.statusName, err)
	}
	if status == nil {
		return nil, nil, fmt.Errorf("the status ConfigMap %s/%s does not exist: the cutover creates it before its first step", cfg.statusNS, cfg.statusName)
	}
	k, err := readKit(ctx, d.cluster)
	if err != nil {
		return nil, nil, err
	}
	// In mode minted credential-install runs provider-identity: a run whose
	// image lacks it stops here, before it changes anything.
	if k.mode == "minted" {
		if _, err := d.lookPath(d.identityBin); err != nil {
			return nil, nil, fmt.Errorf("CLOUD_CREDENTIAL_MODE is minted and the binary %s (--provider-identity) is not on PATH: %w", d.identityBin, err)
		}
	}
	p := &pivot{cfg: cfg, d: d, kit: k, status: status, red: red}
	bucketSecret, bucketKeys := cfg.bucketSecret, bucketSecretKeys
	if k.stateSecret != "" {
		bucketSecret, bucketKeys = stateNamespace+"/"+k.stateSecret, stateSecretKeys
	}
	if p.bucket, err = readCreds(ctx, d.cluster, "bucket-credentials-secret", bucketSecret, cfg.bucketCreds, bucketKeys, []string{"access-key", "secret-key"}); err != nil {
		return nil, nil, fmt.Errorf("read the bucket's key pair: %w", err)
	}
	red.add(values(p.bucket)...)
	for _, v := range p.bucket {
		if strings.ContainsAny(v, " \t\r\n") {
			return nil, nil, errors.New("the bucket's key pair holds a space or a line break")
		}
	}
	if !safe.MatchString(cfg.baoAddr) {
		return nil, nil, fmt.Errorf("the OpenBao address %q holds a character a run does not write into an OpenTofu file", cfg.baoAddr)
	}
	cleanup, err := p.workFolder()
	if err != nil {
		return nil, nil, err
	}
	if err := writeSecretFile(filepath.Join(p.work, "s3-credentials"), []byte("[default]\naws_access_key_id = "+p.bucket["access-key"]+"\naws_secret_access_key = "+p.bucket["secret-key"]+"\n")); err != nil {
		cleanup()
		return nil, nil, err
	}
	return p, cleanup, nil
}

// logIn logs in to OpenBao with the service account and writes the token it
// gets over the one file OpenTofu's key provider reads.
func (p *pivot) logIn(ctx context.Context) error {
	kv, token, err := p.d.login(ctx)
	if err != nil {
		return fmt.Errorf("log in to OpenBao with the service account: %w", err)
	}
	p.red.add(token)
	p.kv = kv
	return writeSecretFile(filepath.Join(p.work, "openbao-token"), []byte(token))
}

func subKey(name string) string { return "pivot." + name }

func (p *pivot) steps() []step {
	return []step{
		{stepCredential, p.ownKeyHolds, p.installCredential},
		{stepPush, p.pushHolds, p.pushState},
		{stepPlan, p.planHolds, p.planGate},
		{stepBaseInputs, p.baseInputsHolds, p.baseInputs},
		{stepBaseCommit, p.baseCommitHolds, p.baseCommit},
	}
}

// workFolder makes the run's folder below the work folder, which must be in
// memory, and returns the function that removes it.
func (p *pivot) workFolder() (func(), error) {
	if !safe.MatchString(p.cfg.workdir) {
		return nil, fmt.Errorf("the work folder %q holds a character a run does not write into an OpenTofu file", p.cfg.workdir)
	}
	if !p.cfg.anyDisk {
		mem, err := inMemory(p.cfg.workdir)
		if err != nil {
			return nil, fmt.Errorf("the work folder %s: %w", p.cfg.workdir, err)
		}
		if !mem {
			return nil, fmt.Errorf("the work folder %s is not in memory (tmpfs): the bootstrap state would be written to a disk in clear", p.cfg.workdir)
		}
	}
	dir, err := os.MkdirTemp(p.cfg.workdir, "ownership-pivot-")
	if err != nil {
		return nil, fmt.Errorf("make a folder in the work folder %s: %w", p.cfg.workdir, err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.Mkdir(filepath.Join(dir, "tmp"), 0o700); err != nil {
		cleanup()
		return nil, fmt.Errorf("make the folder of temporary files: %w", err)
	}
	p.work, p.trees = dir, dir
	if p.cfg.treeDir != "" {
		if p.trees, err = os.MkdirTemp(p.cfg.treeDir, "ownership-pivot-"); err != nil {
			cleanup()
			return nil, fmt.Errorf("make a folder in the tree folder %s: %w", p.cfg.treeDir, err)
		}
	}
	cleanAll := func() { _ = os.RemoveAll(p.trees); cleanup() }
	if err := os.Mkdir(p.providers(), 0o700); err != nil {
		cleanAll()
		return nil, fmt.Errorf("make the folder of the providers: %w", err)
	}
	return cleanAll, nil
}

// readFolder reads each file of dir as one value, named by the file. With
// want, exactly those files are read and each must be there; without it,
// every regular file and at least one. Kubernetes' ..data links of a mounted
// Secret are skipped.
func readFolder(dir string, want []string) (map[string]string, error) {
	names := want
	if names == nil {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("the folder %s cannot be read: %w", dir, err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("the folder %s holds no file", dir)
		}
	}
	out := map[string]string{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n)) // #nosec G304 -- a file of the mounted credential folder
		if err != nil {
			return nil, fmt.Errorf("the file %s of %s cannot be read: %w", n, dir, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return nil, fmt.Errorf("the file %s of %s is empty", n, dir)
		}
		out[n] = v
	}
	return out, nil
}

// bucketSecretKeys are the keys of the bucket's key pair in the Secret
// flux-system/object-storage (clusters/_template/bootstrap-secrets/
// object-storage.yaml), by the name a run gives each.
var bucketSecretKeys = map[string]string{"access-key": "s3-access-key", "secret-key": "s3-secret-key"}

// stateNamespace holds the copy of the state's own key pair that the provider
// pod reads too (provider-opentofu.yaml), under the keys stateSecretKeys.
const stateNamespace = "crossplane-system"

var stateSecretKeys = map[string]string{"access-key": "access-key", "secret-key": "secret-key"}

// secretLine is a line of a cloud-credentials document of a pack's main.tf
// that writes a variable to a key: `<key>: "${var.<variable>}"`, or
// `<key>: ${jsonencode(var.<variable>)}`, which quotes the value itself.
var secretLine = regexp.MustCompile(`^\s*([a-z0-9-]+):\s*"?\$\{(?:var\.([a-z0-9_]+)|jsonencode\(var\.([a-z0-9_]+)\))\}"?\s*$`)

// secretKey is the key of cloud-credentials the line l writes a variable to,
// and the variable; ok is false for any other line.
func secretKey(l string) (key, variable string, ok bool) {
	m := secretLine.FindStringSubmatch(l)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2] + m[3], true
}

var (
	// heredocStart opens a heredoc; its name alone on a line closes it.
	heredocStart = regexp.MustCompile(`<<-?([A-Za-z_][A-Za-z0-9_]*)\s*$`)
	credsKind    = regexp.MustCompile(`(?m)^\s*kind:\s*Secret\s*$`)
	credsName    = regexp.MustCompile(`(?m)^\s*name:\s*cloud-credentials\s*$`)
)

// secretDocs are the documents of a main.tf that are the Secret
// cloud-credentials: each heredoc (from its opening line to the line of its
// name alone) and each one-line string (its \n read as line breaks) that holds
// both `kind: Secret` and `name: cloud-credentials`.
func secretDocs(tf string) []string {
	var docs []string
	lines := strings.Split(tf, "\n")
	for i := 0; i < len(lines); i++ {
		doc := strings.ReplaceAll(lines[i], `\n`, "\n")
		if m := heredocStart.FindStringSubmatch(lines[i]); m != nil {
			end := i + 1
			for end < len(lines) && strings.TrimSpace(lines[end]) != m[1] {
				end++
			}
			doc, i = strings.Join(lines[i+1:end], "\n"), end
		}
		if credsKind.MatchString(doc) && credsName.MatchString(doc) {
			docs = append(docs, doc)
		}
	}
	return docs
}

// packSecretKeys reads, from the pack's bootstrap module dir of the fetched
// tree, the key of the Secret flux-system/cloud-credentials that holds each
// credential field of the pack's profile.yaml, as the pack's own module writes
// it: a line of a cloud-credentials document of main.tf maps the field its
// variable names, the field itself or the field after the pack's name and "_",
// to the line's key. A pack whose module writes no cloud-credentials has no
// Secret mode; one that writes a field to two keys is refused; one that writes
// no field (a pack without a cloud key) maps none, and the run reads no key.
func packSecretKeys(dir, provider string) (map[string]string, error) {
	fields, err := profileFields(dir)
	if err != nil {
		return nil, err
	}
	tf, err := os.ReadFile(filepath.Join(dir, "main.tf")) // #nosec G304 -- a file of the fetched tree
	if err != nil {
		return nil, fmt.Errorf("read the pack's main.tf: %w", err)
	}
	docs := secretDocs(string(tf))
	if len(docs) == 0 {
		return nil, errors.New("the pack's main.tf writes no Secret cloud-credentials: the pack has no Secret mode")
	}
	keys := map[string]string{}
	for _, doc := range docs {
		for _, l := range strings.Split(doc, "\n") {
			key, variable, ok := secretKey(l)
			if !ok {
				continue
			}
			for _, field := range []string{variable, strings.TrimPrefix(variable, provider+"_")} {
				if !fields[field] {
					continue
				}
				if other, ok := keys[field]; ok && other != key {
					return nil, fmt.Errorf("the pack's main.tf writes the credential %s to the keys %s and %s of cloud-credentials", field, other, key)
				}
				keys[field] = key
			}
		}
	}
	return keys, nil
}

// storageLine is a line of a pack's main.tf that gives first boot a part of the
// object storage's key pair, and storageVar one that gives it a variable.
var (
	storageLine = regexp.MustCompile(`(?m)^\s*object_storage_(access|secret)_key\s*=\s*(.*?)\s*$`)
	storageVar  = regexp.MustCompile(`^var\.([a-z0-9_]+)$`)
)

// packObjectStorageFields reads, from the pack's bootstrap module dir of the
// fetched tree, which credential fields of the pack's profile are the key pair
// first boot writes into the object storage's Secret: the field the variable
// names, itself or after the pack's name and "_". A pack that gives first boot
// anything else, such as a key pair its module creates for the bucket alone,
// maps none. One that takes only a part of the pair from the cloud key, or two
// different keys, is refused.
func packObjectStorageFields(dir, provider string) (map[string]string, error) {
	fields, err := profileFields(dir)
	if err != nil {
		return nil, err
	}
	tf, err := os.ReadFile(filepath.Join(dir, "main.tf")) // #nosec G304 -- a file of the fetched tree
	if err != nil {
		return nil, fmt.Errorf("read the pack's main.tf: %w", err)
	}
	from, out := map[string]string{}, map[string]string{}
	for line := range strings.Lines(string(tf)) {
		if !strings.Contains(line, "object_storage_") {
			continue // The expression over a whole module is slow.
		}
		m := storageLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		part := m[1] + "-key"
		if cur, ok := from[part]; ok && cur != m[2] {
			return nil, fmt.Errorf("the pack's main.tf gives the object storage's %s as %s and as %s", part, cur, m[2])
		}
		from[part] = m[2]
		v := storageVar.FindStringSubmatch(m[2])
		if v == nil {
			continue
		}
		for _, field := range []string{v[1], strings.TrimPrefix(v[1], provider+"_")} {
			if fields[field] {
				out[part] = field
			}
		}
	}
	if len(out) == 1 {
		return nil, fmt.Errorf("the pack's main.tf takes one part of the object storage's key pair from the cloud key and not the other: %v", out)
	}
	return out, nil
}

// readCreds reads a credential into memory: with ref (namespace/name) the
// mapped keys of that Secret through the API server, so that the Pod mounts
// no Secret of another namespace; without, the files of the folder dir.
func readCreds(ctx context.Context, c cluster, flagName, ref, dir string, keys map[string]string, want []string) (map[string]string, error) {
	if ref == "" {
		return readFolder(dir, want)
	}
	ns, name, err := objectRef(flagName, ref)
	if err != nil {
		return nil, err
	}
	if keys == nil {
		return nil, fmt.Errorf("--%s is set, but the run knows no key of the Secret %s for this provider", flagName, ref)
	}
	out := map[string]string{}
	for n, key := range keys {
		v, err := c.secret(ctx, ns, name, key)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", n, err)
		}
		out[n] = v
	}
	return out, nil
}

// objectRef splits namespace/name.
func objectRef(flagName, s string) (ns, name string, err error) {
	parts := strings.Split(s, "/")
	if len(parts) != 2 || !packName.MatchString(parts[0]) || !packName.MatchString(parts[1]) {
		return "", "", fmt.Errorf("--%s %q is not namespace/name", flagName, s)
	}
	return parts[0], parts[1], nil
}

func values(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func writeSecretFile(path string, b []byte) error {
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

// redactor cuts every value it knows out of a line.
type redactor struct{ secrets []string }

func (r *redactor) add(v ...string) {
	for _, s := range v {
		if len(s) >= 4 {
			r.secrets = append(r.secrets, s)
		}
	}
	// The longest first, so that a value holding another is cut whole.
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

func (r *redactor) clean(s string) string {
	for _, v := range r.secrets {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

func (r *redactor) error(err error) error {
	if err == nil {
		return nil
	}
	return cleanError{msg: r.clean(err.Error()), transient: errors.Is(err, ops.ErrTransient)}
}

// cleanError is an error with its values cut out that keeps its transience.
type cleanError struct {
	msg       string
	transient bool
}

func (e cleanError) Error() string { return e.msg }

func (e cleanError) Is(target error) bool { return e.transient && target == ops.ErrTransient }
