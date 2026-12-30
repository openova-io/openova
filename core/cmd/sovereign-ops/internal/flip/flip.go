// Package flip is the subcommand upstream-flip of sovereign-ops, the step of
// the hand-over that moves every region of a Sovereign from the parent's
// registry to its own.
//
// It changes three keys of the variables document (contract C5) of every
// region, in ONE commit of the commit library gitwrite (scope
// RegionPlatform, module root): in the file
// clusters/<fqdn>/regions/<region>/platform/root/sovereign-variables.yaml,
// SOVEREIGN_CONSUME becomes local, REGISTRY_HOST the region's own
// LOCAL_REGISTRY_HOST and REGISTRY_SCHEME https, which is what Flipped of
// core/controllers/pkg/upstream does. Every other key, label and annotation
// stays, except the annotation catalyst.openova.io/change-id, which names
// the commit. Each file is written only if it still has the blob it was read
// as. A region already flipped is not written; when every region is, nothing
// is committed, so a second run changes nothing.
//
// The same commit rewrites platform/root/source-catalog.yaml of every region,
// the OCIRepository flux-system/catalog that delivers the kit: the first boot
// wrote its address as a literal, so no variable moves it. Its url becomes
// the kit of the region's own registry, where the step harbor-prewarm copied
// the running release, with the login of that registry; its signature check
// stays. A Sovereign installed from a candidate names the candidate's id as
// the tag, a name its own registry does not hold: the tag becomes the version
// that candidate runs as (RELEASE_RUNNING_VERSION).
//
// Before it commits, in the cluster it runs in and in every peer region of
// --kubeconfig-dir, it gives the source controller the registry's own chain:
// the Secret flux-system/cutover-harbor-ca holds the certificates of ca.crt
// (tls.crt when ca.crt is empty) of kube-system/sovereign-wildcard-tls-<fqdn
// with dashes>; slot 03 of the kit mounts it, optional, as a second
// certificate directory of SSL_CERT_DIR beside the system roots. The flip
// then restarts source-controller, by the hash of the chain on its pod
// template, and waits for the new pod Ready: the controller reads its roots
// once, when it starts. No source gets a certSecretRef.
//
// Flux then applies the document and every source that reads the variables
// follows it. upstream-flip patches no source. It waits until no
// GitRepository, OCIRepository, HelmRepository, Crossplane Provider or
// Function names an ORIGIN_REGISTRY_HOST of the documents, every source is
// Ready for its current generation (a HelmRepository of type oci reports no
// Ready and is exempt) and every package is Installed and Healthy. It then
// asks every HelmChart whose source is a HelmRepository of type oci on a
// region's LOCAL_REGISTRY_HOST for a reconcile (reconcile.fluxcd.io/
// requestedAt, the change ID) and waits until each has handled it
// (lastHandledReconcileAt) and is Ready; a chart that handled it and is not
// Ready fails the step with the chart's own message. When the wait does not
// end within --timeout it fails and lists every object that still lags.
package flip

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"sigs.k8s.io/yaml"
)

// The three keys of the variables document that the flip sets, and the
// values it sets them to. TestFlipMatchesUpstream ties them to Flipped of
// core/controllers/pkg/upstream, which this module does not import.
const (
	keyConsume   = "SOVEREIGN_CONSUME"
	keyHost      = "REGISTRY_HOST"
	keyScheme    = "REGISTRY_SCHEME"
	keyLocal     = "LOCAL_REGISTRY_HOST"
	keyOrigin    = "ORIGIN_REGISTRY_HOST"
	consumeLocal = "local"
	schemeLocal  = "https"
	changeIDKey  = "catalyst.openova.io/change-id"
	variables    = "sovereign-variables.yaml"
	catalog      = "source-catalog.yaml"

	keyReleasePath = "REGISTRY_PATH_RELEASE"
	// defaultPullSecret is what the kit's sources name when a document has no
	// REGISTRY_PULL_SECRET (${REGISTRY_PULL_SECRET:=ghcr-pull}).
	defaultPullSecret = "ghcr-pull"
	keyRunning        = "RELEASE_RUNNING_VERSION"
	releasePath       = "/api/v1/namespaces/flux-system/configmaps/sovereign-release"
)

// candidateID is the tag of a release candidate, IsCandidateID of
// core/controllers/pkg/upstream, which this module does not import.
var candidateID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)

// Main parses the flags of upstream-flip, commits the flip, or with --back the
// way back, and waits for every region's sources and packages.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("upstream-flip", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fqdn := fs.String("fqdn", "", "the Sovereign's FQDN (required)")
	repo := fs.String("repo", "openova/sovereign-regions", "the Sovereign's repository, <owner>/<name>")
	gitURL := fs.String("git-url", "", "base URL of the Gitea server (required)")
	tokenFile := fs.String("git-token-file", "", "file that holds the Gitea access token (required)")
	kubeconfigs := fs.String("kubeconfig-dir", "/secondary-kubeconfigs", "folder of one <region>.yaml kubeconfig per peer region; absent or empty: none")
	timeout := fs.Duration("timeout", 30*time.Minute, "how long to wait for every source and package")
	interval := fs.Duration("interval", 20*time.Second, "time between two checks")
	back := fs.Bool("back", false, "take the flip back: every region consumes the registry it came from")
	err := fs.Parse(args)
	owner, name, _ := strings.Cut(*repo, "/")
	if err != nil || *fqdn == "" || *gitURL == "" || *tokenFile == "" || fs.NArg() != 0 || owner == "" || name == "" ||
		strings.Contains(name, "/") || *timeout <= 0 || *interval <= 0 {
		return nil, errors.New("usage: upstream-flip --fqdn <fqdn> --git-url <url> --git-token-file <file> [--repo <owner>/<name>] [--kubeconfig-dir <dir>] [--timeout <d>] [--interval <d>] [--back]")
	}
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(token)) == "" {
		return nil, fmt.Errorf("the token file %s is empty", *tokenFile)
	}
	primary, err := inCluster()
	if err != nil {
		return nil, err
	}
	targets := []Target{{Name: "primary", Cluster: primary}}
	peers, err := peerClusters(*kubeconfigs)
	if err != nil {
		return nil, err
	}
	targets = append(targets, peers...)
	w, err := gitwrite.New(gitwrite.Config{BaseURL: *gitURL, Tokens: gitwrite.SharedTokenSource(strings.TrimSpace(string(token))),
		RobotDomain: "robots." + *fqdn})
	if err != nil {
		return nil, err
	}
	step := run
	if *back {
		step = runBack
	}
	return step(ctx, w, gitwrite.Repo{Owner: owner, Name: name}, *fqdn, targets, time.Now().Add(*timeout), *interval)
}

// run gives every target the registry's chain, commits the flip, then waits
// for the sources and packages and for the charts, all before deadline.
func run(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, fqdn string, targets []Target, deadline time.Time, interval time.Duration) ([]string, error) {
	var evidence []string
	for _, t := range targets {
		e, err := Trust(ctx, t, fqdn, deadline, interval)
		if err != nil {
			return evidence, err
		}
		evidence = append(evidence, e)
	}
	running, err := oneRelease(ctx, targets)
	if err != nil {
		return evidence, err
	}
	flipped, p, err := Flip(ctx, w, repo, fqdn, running)
	evidence = append(evidence, flipped...)
	if err != nil {
		return evidence, err
	}
	waited, err := Await(ctx, targets, p.Origins, time.Until(deadline), interval)
	evidence = append(evidence, waited...)
	if err != nil {
		return evidence, err
	}
	pulled, err := AwaitCharts(ctx, targets, p.Locals, p.ChangeID, deadline, interval)
	return append(evidence, pulled...), err
}

// oneRelease is the release every region runs, empty when none records one.
// The flip is one commit for all regions and names one release in it, so
// regions that run different ones are refused before anything is committed.
func oneRelease(ctx context.Context, targets []Target) (string, error) {
	var first string
	for i, t := range targets {
		v, err := runningRelease(ctx, t.Cluster)
		if err != nil {
			return "", fmt.Errorf("%s: %w", t.Name, err)
		}
		if i == 0 {
			first = v
		} else if v != first {
			return "", fmt.Errorf("%s runs the release %q and %s runs %q: bring every region to one release first", targets[0].Name, first, t.Name, v)
		}
	}
	return first, nil
}

// runningRelease is the release one region runs, as its kit records it;
// empty when the cluster holds no such record.
func runningRelease(ctx context.Context, c Cluster) (string, error) {
	cm, err := c.Get(ctx, releasePath)
	if err != nil {
		return "", fmt.Errorf("read the running release: %w", err)
	}
	data, _ := cm["data"].(map[string]interface{})
	v, _ := data[keyRunning].(string)
	return strings.TrimSpace(v), nil
}

// Plan is what Flip found in the documents: the change ID of this run (used
// for the commit, and for the reconcile request even when nothing was
// committed), the origin registry hosts the documents named before the flip
// and the regions' LOCAL_REGISTRY_HOST values (empty values are left out).
type Plan struct {
	ChangeID        string
	Origins, Locals []string
}

// Flip commits the flip of every region of the Sovereign fqdn in repo, in
// one commit, and returns the evidence and the Plan. running is the release
// the Sovereign runs; only a catalog that names a candidate needs it. A
// region whose root holds no catalog file is named in the evidence: nothing
// here can move that source, and Await judges the live object.
func Flip(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, fqdn, running string) ([]string, Plan, error) {
	p := Plan{ChangeID: gitwrite.NewChangeID()}
	regions, err := gitwrite.Regions(ctx, w, repo, fqdn)
	if err != nil {
		return nil, p, gitError("list the regions of "+fqdn, err)
	}
	if len(regions) == 0 {
		return nil, p, fmt.Errorf("clusters/%s/regions holds no region folder; seed-repo has not run", fqdn)
	}
	scope := gitwrite.RegionPlatform(fqdn, []string{"root"}, regions)
	ch := gitwrite.Change{Scope: scope, Repo: repo, Summary: "upstream-flip: every region consumes its own registry",
		ChangeID: p.ChangeID, Via: gitwrite.ViaController}
	var evidence []string
	originSet, localSet := map[string]bool{}, map[string]bool{}
	for _, region := range regions {
		root := "clusters/" + fqdn + "/regions/" + region + "/platform/root/"
		path := root + variables
		b, sha, err := w.Read(ctx, scope, repo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			return nil, p, fmt.Errorf("%s does not exist; seed-repo has not run for region %s", path, region)
		}
		if err != nil {
			return nil, p, gitError("read "+path, err)
		}
		out, hosts, changed, err := flipDocument(b, p.ChangeID)
		if err != nil {
			return nil, p, fmt.Errorf("%s: %w", path, err)
		}
		localSet[hosts[1]] = true
		if hosts[0] != "" {
			originSet[hosts[0]] = true
		}
		if changed {
			ch.Files = append(ch.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha})
		} else {
			evidence = append(evidence, "flipped already: "+path)
		}
		catPath := root + catalog
		cat, catSHA, err := w.Read(ctx, scope, repo, catPath)
		if errors.Is(err, gitwrite.ErrNotFound) {
			evidence = append(evidence, "not in Git, so not moved: "+catPath)
			continue
		}
		if err != nil {
			return nil, p, gitError("read "+catPath, err)
		}
		out, changed, err = flipCatalog(cat, b, running, p.ChangeID)
		if err != nil {
			return nil, p, fmt.Errorf("%s: %w", catPath, err)
		}
		if changed {
			ch.Files = append(ch.Files, gitwrite.FileChange{Path: catPath, Op: gitwrite.OpUpsert, Content: out, IfMatch: catSHA})
		} else {
			evidence = append(evidence, "flipped already: "+catPath)
		}
	}
	p.Origins, p.Locals = sorted(originSet), sorted(localSet)
	if len(ch.Files) == 0 {
		return evidence, p, nil
	}
	res, err := w.Commit(ctx, ch)
	if err != nil {
		return nil, p, gitError("commit the flip", err)
	}
	evidence = append(evidence, "commit "+res.Commit)
	for _, f := range ch.Files {
		evidence = append(evidence, "flipped "+f.Path)
	}
	return evidence, p, nil
}

func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// flipDocument returns the ConfigMap b with the three keys flipped and the
// change ID set, the ORIGIN_REGISTRY_HOST and LOCAL_REGISTRY_HOST it names,
// and whether a key had another value. A document without
// LOCAL_REGISTRY_HOST cannot be flipped.
func flipDocument(b []byte, changeID string) ([]byte, [2]string, bool, error) {
	var cm map[string]interface{}
	if err := yaml.Unmarshal(b, &cm); err != nil {
		return nil, [2]string{}, false, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := cm["metadata"].(map[string]interface{})
	data, _ := cm["data"].(map[string]interface{})
	if cm["kind"] != "ConfigMap" || meta == nil || meta["name"] != "sovereign-variables" || data == nil {
		return nil, [2]string{}, false, errors.New("not the ConfigMap sovereign-variables with a data map")
	}
	local, _ := data[keyLocal].(string)
	if local == "" {
		return nil, [2]string{}, false, fmt.Errorf("has no value %s, so the region has no registry of its own to flip to", keyLocal)
	}
	origin, _ := data[keyOrigin].(string)
	hosts := [2]string{origin, local}
	want := map[string]string{keyConsume: consumeLocal, keyHost: local, keyScheme: schemeLocal}
	before, err := snapshot(data, documentFields)
	if err != nil {
		return nil, [2]string{}, false, err
	}
	changed := false
	for k, v := range want {
		if data[k] != v {
			data[k], changed = v, true
		}
	}
	if !changed {
		return nil, hosts, false, nil
	}
	annotate(meta, changeID)
	if before[keyConsume] != consumeLocal {
		if err := keep(meta, record{Fields: before}); err != nil {
			return nil, [2]string{}, false, err
		}
	}
	out, err := yaml.Marshal(cm)
	if err != nil {
		return nil, [2]string{}, false, err
	}
	return out, hosts, true, nil
}

func annotate(meta map[string]interface{}, changeID string) {
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
		meta["annotations"] = annotations
	}
	annotations[changeIDKey] = changeID
}

// flipCatalog returns the OCIRepository b that delivers the kit, moved to the
// registry of its own region, and whether anything had to change. document is
// the region's variables document, before or after its own flip: the keys read
// here are none that the flip sets. The url, the login and a candidate's tag
// change; insecure goes, as the region's registry serves https; every other
// field, the signature check among them, stays.
func flipCatalog(b, document []byte, running, changeID string) ([]byte, bool, error) {
	var vars struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(document, &vars); err != nil {
		return nil, false, fmt.Errorf("the region's variables document: %w", err)
	}
	var o map[string]interface{}
	if err := yaml.Unmarshal(b, &o); err != nil {
		return nil, false, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := o["metadata"].(map[string]interface{})
	spec, _ := o["spec"].(map[string]interface{})
	if o["kind"] != "OCIRepository" || meta == nil || meta["name"] != "catalog" || spec == nil {
		return nil, false, errors.New("not the OCIRepository catalog with a spec")
	}
	path := strings.Trim(vars.Data[keyReleasePath], "/")
	if path == "" {
		return nil, false, fmt.Errorf("the region's variables document has no value %s, so the kit's place in its own registry is unknown", keyReleasePath)
	}
	before, err := snapshot(spec, catalogFields)
	if err != nil {
		return nil, false, err
	}
	changed := false
	set := func(m map[string]interface{}, k, v string) {
		if m[k] != v {
			m[k], changed = v, true
		}
	}
	set(spec, "url", "oci://"+vars.Data[keyLocal]+"/"+path+"/catalyst-kit")
	secret, _ := spec["secretRef"].(map[string]interface{})
	if secret == nil {
		secret = map[string]interface{}{}
		spec["secretRef"] = secret
	}
	set(secret, "name", cmp.Or(vars.Data["REGISTRY_PULL_SECRET"], defaultPullSecret))
	if _, ok := spec["insecure"]; ok {
		delete(spec, "insecure")
		changed = true
	}
	ref, _ := spec["ref"].(map[string]interface{})
	if tag, _ := ref["tag"].(string); candidateID.MatchString(tag) {
		if running == "" {
			return nil, false, fmt.Errorf("names the candidate %s, which the region's own registry does not hold by that name, and ConfigMap flux-system/sovereign-release has no %s to name instead", tag, keyRunning)
		}
		set(ref, "tag", running)
	}
	if !changed {
		return nil, false, nil
	}
	annotate(meta, changeID)
	if was, _ := before["url"].(string); host(was) != vars.Data[keyLocal] {
		tag, _ := ref["tag"].(string)
		if err := keep(meta, record{Fields: before, Tag: tag}); err != nil {
			return nil, false, err
		}
	}
	out, err := yaml.Marshal(o)
	return out, err == nil, err
}

// gitError describes a failed call to the commit library. A Git server that
// did not answer, and a file another writer changed first, may be retried:
// the next run reads the documents again.
func gitError(what string, err error) error {
	err = fmt.Errorf("%s: %w", what, err)
	if errors.Is(err, gitwrite.ErrUnavailable) || gitwrite.IsConflict(err) {
		return ops.Transient(err)
	}
	return err
}

// Target is one region's cluster that Await reads.
type Target struct {
	Name    string
	Cluster Cluster
}

// Cluster reads and writes one region's objects. List gives the objects of
// one resource in every namespace (none when the cluster does not serve it);
// Get the object at an API path (nil when absent); Send POSTs, PUTs or
// merge-PATCHes one. A cluster that did not answer, and a write that met a
// newer version, give an error that wraps ops.ErrTransient.
type Cluster interface {
	List(ctx context.Context, apiVersion, resource string) ([]map[string]interface{}, error)
	Get(ctx context.Context, path string) (map[string]interface{}, error)
	Send(ctx context.Context, method, path string, body map[string]interface{}) error
}

// watched are the resources Await reads; field is the address of the object.
var watched = []struct {
	apiVersion, resource, kind, field string
	pkg                               bool
}{
	{"source.toolkit.fluxcd.io/v1", "gitrepositories", "GitRepository", "url", false},
	{"source.toolkit.fluxcd.io/v1", "ocirepositories", "OCIRepository", "url", false},
	{"source.toolkit.fluxcd.io/v1", "helmrepositories", "HelmRepository", "url", false},
	{"pkg.crossplane.io/v1", "providers", "Provider", "package", true},
	{"pkg.crossplane.io/v1", "functions", "Function", "package", true},
}

// Await checks the targets every interval until none lags, and fails after
// timeout naming each object that still lags.
func Await(ctx context.Context, targets []Target, origins []string, timeout, interval time.Duration) ([]string, error) {
	deadline := time.Now().Add(timeout)
	for {
		lagging, counts, unreadable := check(ctx, targets, origins)
		if len(lagging) == 0 && unreadable == 0 {
			var evidence []string
			for _, t := range targets {
				evidence = append(evidence, fmt.Sprintf("region %s: %d sources and packages ready, none names %s", t.Name, counts[t.Name], originList(origins)))
			}
			return evidence, nil
		}
		if !time.Now().Before(deadline) {
			err := fmt.Errorf("after %s, %d object(s) still lag: %s", timeout, len(lagging), strings.Join(lagging, "; "))
			if len(lagging) == unreadable {
				return nil, ops.Transient(err)
			}
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ops.Transient(fmt.Errorf("stopped while %d object(s) lag: %s", len(lagging), strings.Join(lagging, "; ")))
		case <-time.After(interval):
		}
	}
}

func originList(origins []string) string {
	if len(origins) == 0 {
		return "an origin registry"
	}
	return strings.Join(origins, " or ")
}

// check reads every watched resource of every target once. It returns the
// lagging objects, sorted, the objects it read per target, and how many of
// the lagging entries are a resource that could not be read.
func check(ctx context.Context, targets []Target, origins []string) ([]string, map[string]int, int) {
	var lagging []string
	counts := map[string]int{}
	unreadable := 0
	for _, t := range targets {
		for _, r := range watched {
			items, err := t.Cluster.List(ctx, r.apiVersion, r.resource)
			if err != nil {
				lagging = append(lagging, fmt.Sprintf("%s: cannot list %s: %v", t.Name, r.resource, err))
				unreadable++
				continue
			}
			for _, obj := range items {
				counts[t.Name]++
				if why := lags(obj, r.kind, r.field, r.pkg, origins); why != "" {
					lagging = append(lagging, fmt.Sprintf("%s %s %s: %s", t.Name, r.kind, objectName(obj), why))
				}
			}
		}
	}
	sort.Strings(lagging)
	return lagging, counts, unreadable
}

// lags says why one object lags, or "" when it does not.
func lags(obj map[string]interface{}, kind, field string, pkg bool, origins []string) string {
	spec, _ := obj["spec"].(map[string]interface{})
	addr, _ := spec[field].(string)
	h := host(addr)
	for _, o := range origins {
		if h == o {
			return fmt.Sprintf("%s %s names the origin registry %s", field, addr, o)
		}
	}
	if pkg {
		for _, c := range []string{"Installed", "Healthy"} {
			if s, msg := condition(obj, c); s != "True" {
				return fmt.Sprintf("%s is %s: %s", c, orNone(s), msg)
			}
		}
		return ""
	}
	if kind == "HelmRepository" && spec["type"] == "oci" {
		return ""
	}
	meta, _ := obj["metadata"].(map[string]interface{})
	status, _ := obj["status"].(map[string]interface{})
	gen, observed := fmt.Sprint(meta["generation"]), fmt.Sprint(status["observedGeneration"])
	if meta["generation"] != nil && gen != observed {
		return fmt.Sprintf("generation %s is not reconciled yet (observed %s)", gen, observed)
	}
	if s, msg := condition(obj, "Ready"); s != "True" {
		return fmt.Sprintf("Ready is %s: %s", orNone(s), msg)
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "absent"
	}
	return s
}

// condition returns the status and message of the condition typ.
func condition(obj map[string]interface{}, typ string) (string, string) {
	status, _ := obj["status"].(map[string]interface{})
	conds, _ := status["conditions"].([]interface{})
	for _, c := range conds {
		m, _ := c.(map[string]interface{})
		if m["type"] == typ {
			s, _ := m["status"].(string)
			msg, _ := m["message"].(string)
			return s, msg
		}
	}
	return "", ""
}

// objectName is <namespace>/<name>, or <name> for a cluster-scoped object.
func objectName(obj map[string]interface{}) string {
	meta, _ := obj["metadata"].(map[string]interface{})
	name, _ := meta["name"].(string)
	if ns, _ := meta["namespace"].(string); ns != "" {
		return ns + "/" + name
	}
	return name
}

// host is the host and optional port of an address: a URL with a scheme or
// an image reference without one.
func host(addr string) string {
	if _, rest, ok := strings.Cut(addr, "://"); ok {
		addr = rest
	}
	h, _, _ := strings.Cut(addr, "/")
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	return h
}

// peerClusters reads one kubeconfig per *.yaml file of dir, sorted by name.
// An absent folder is a Sovereign of one region.
func peerClusters(dir string) ([]Target, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []Target
	for _, f := range files {
		c, err := fromKubeconfig(f)
		if err != nil {
			return nil, err
		}
		out = append(out, Target{Name: strings.TrimSuffix(filepath.Base(f), ".yaml"), Cluster: c})
	}
	return out, nil
}

// The registry's chain that Trust gives the source controller, and the
// annotations the flip writes.
const (
	chainStore      = "/api/v1/namespaces/flux-system/secrets"
	chainSecret     = "cutover-harbor-ca"
	chainKey        = "ca.crt"
	chainAnnotation = "catalyst.openova.io/registry-chain"
	controller      = "/apis/apps/v1/namespaces/flux-system/deployments/source-controller"
	requestedAt     = "reconcile.fluxcd.io/requestedAt"
)

// Trust gives the source controller of one region the registry's own chain:
// the certificates of ca.crt of kube-system/sovereign-wildcard-tls-<fqdn with
// dashes>, or of tls.crt when ca.crt holds none, go to the Secret
// flux-system/cutover-harbor-ca under ca.crt, alone. The chain is written
// even when a public authority issued it: the Secret does not tell whether
// the controller's system roots hold the issuer, the next certificate may
// come from a staging issuer, and an extra anchor changes no chain the roots
// already verify. When the pod template of source-controller does not carry
// the chain's hash, Trust sets it, which restarts the controller (it reads
// its roots once, at start), and waits until the new pod is Ready. A
// source-controller of no replica fails the step at once.
func Trust(ctx context.Context, t Target, fqdn string, deadline time.Time, interval time.Duration) (string, error) {
	src := "sovereign-wildcard-tls-" + strings.ReplaceAll(fqdn, ".", "-")
	s, err := t.Cluster.Get(ctx, "/api/v1/namespaces/kube-system/secrets/"+src)
	if err != nil {
		return "", fmt.Errorf("%s: read kube-system/%s: %w", t.Name, src, err)
	}
	chain := certificates(s, "ca.crt")
	if len(chain) == 0 {
		chain = certificates(s, "tls.crt")
	}
	if len(chain) == 0 {
		return "", fmt.Errorf("%s: kube-system/%s holds no certificate under ca.crt or tls.crt, so the source controller cannot be given the registry's chain; nothing is committed", t.Name, src)
	}
	sum := sha256.Sum256(chain)
	hash := hex.EncodeToString(sum[:])
	if err := writeChain(ctx, t.Cluster, chain); err != nil {
		return "", fmt.Errorf("%s: write flux-system/%s: %w", t.Name, chainSecret, err)
	}
	dep, err := t.Cluster.Get(ctx, controller)
	if err == nil && field(dep, "spec", "template", "metadata", "annotations", chainAnnotation) != hash {
		err = t.Cluster.Send(ctx, http.MethodPatch, controller, map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": map[string]interface{}{chainAnnotation: hash}}}}})
	}
	for err == nil {
		if dep, err = t.Cluster.Get(ctx, controller); err != nil {
			break
		}
		if fmt.Sprint(field(dep, "spec", "replicas")) == "0" {
			return "", fmt.Errorf("%s: flux-system/source-controller has no replica (spec.replicas is 0), so no pod can start with the registry chain; scale it up and run the step again; nothing is committed", t.Name)
		}
		why := rollout(dep)
		if why == "" {
			return fmt.Sprintf("region %s: source-controller runs with the registry chain %s of kube-system/%s", t.Name, hash[:12], src), nil
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("%s: flux-system/source-controller did not restart with the registry chain: %s", t.Name, why)
		}
		select {
		case <-ctx.Done():
			return "", ops.Transient(fmt.Errorf("%s: stopped while flux-system/source-controller restarts: %s", t.Name, why))
		case <-time.After(interval):
		}
	}
	return "", fmt.Errorf("%s: restart flux-system/source-controller: %w", t.Name, err)
}

// writeChain creates or replaces the Secret flux-system/cutover-harbor-ca so
// that it holds chain, alone; a Secret that holds it already is left alone.
func writeChain(ctx context.Context, c Cluster, chain []byte) error {
	data := map[string]interface{}{chainKey: base64.StdEncoding.EncodeToString(chain)}
	cur, err := c.Get(ctx, chainStore+"/"+chainSecret)
	switch {
	case err != nil:
		return err
	case cur == nil:
		return c.Send(ctx, http.MethodPost, chainStore, map[string]interface{}{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
			"metadata": map[string]interface{}{"name": chainSecret, "namespace": "flux-system",
				"labels": map[string]interface{}{"app.kubernetes.io/managed-by": "sovereign-ops", "bp.openova.io/cutover-step": "upstream-flip"}},
			"data": data})
	case reflect.DeepEqual(cur["data"], data):
		return nil
	}
	cur["data"] = data
	return c.Send(ctx, http.MethodPut, chainStore+"/"+chainSecret, cur)
}

// certificates returns the PEM certificates under key of the Secret s and
// nothing else of it.
func certificates(s map[string]interface{}, key string) []byte {
	v, _ := field(s, "data", key).(string)
	rest, err := base64.StdEncoding.DecodeString(v)
	var out []byte
	for err == nil {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if _, perr := x509.ParseCertificate(b.Bytes); b.Type == "CERTIFICATE" && perr == nil {
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b.Bytes})...)
		}
	}
	return out
}

// rollout says why the Deployment dep has not rolled out, or "" when every
// replica runs its current template and is Ready. The API server leaves a
// count of 0 out of the status: it is absent.
func rollout(dep map[string]interface{}) string {
	if dep == nil {
		return "it does not exist"
	}
	want := "1"
	if r := field(dep, "spec", "replicas"); r != nil {
		want = fmt.Sprint(r)
	}
	if gen, observed := fmt.Sprint(field(dep, "metadata", "generation")), fmt.Sprint(field(dep, "status", "observedGeneration")); gen != observed {
		return fmt.Sprintf("generation %s is not observed yet (observed %s)", gen, observed)
	}
	for _, k := range []string{"replicas", "updatedReplicas", "readyReplicas", "availableReplicas"} {
		got := ""
		if v := field(dep, "status", k); v != nil {
			got = fmt.Sprint(v)
		}
		if got != want {
			return fmt.Sprintf("status.%s is %s, want %s", k, orNone(got), want)
		}
	}
	return ""
}

// field is the value at the path keys of obj, or nil.
func field(obj map[string]interface{}, keys ...string) interface{} {
	var v interface{} = obj
	for _, k := range keys {
		m, _ := v.(map[string]interface{})
		v = m[k]
	}
	return v
}

// AwaitCharts asks every HelmChart whose source is a HelmRepository of type
// oci on a host of locals for a reconcile (reconcile.fluxcd.io/requestedAt =
// changeID) and waits until each has handled it (lastHandledReconcileAt) and
// is Ready. A chart that handled it and is not Ready did not pull: the step
// fails at once with the chart's own message. No other chart is touched.
func AwaitCharts(ctx context.Context, targets []Target, locals []string, changeID string, deadline time.Time, interval time.Duration) ([]string, error) {
	for {
		var lagging, failed, evidence []string
		unreadable := 0
		for _, t := range targets {
			n, l, f, err := charts(ctx, t, locals, changeID)
			if err != nil {
				lagging, unreadable = append(lagging, fmt.Sprintf("%s: %v", t.Name, err)), unreadable+1
			}
			lagging, failed = append(lagging, l...), append(failed, f...)
			evidence = append(evidence, fmt.Sprintf("region %s: %d chart(s) of the local registry handled reconcile request %s and are Ready", t.Name, n, changeID))
		}
		switch {
		case len(failed) > 0:
			return nil, fmt.Errorf("%d chart(s) did not pull from the local registry: %s", len(failed), strings.Join(failed, "; "))
		case len(lagging) == 0:
			return evidence, nil
		case !time.Now().Before(deadline):
			err := fmt.Errorf("%d chart(s) still lag: %s", len(lagging), strings.Join(lagging, "; "))
			if len(lagging) == unreadable {
				return nil, ops.Transient(err)
			}
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ops.Transient(fmt.Errorf("stopped while %d chart(s) lag: %s", len(lagging), strings.Join(lagging, "; ")))
		case <-time.After(interval):
		}
	}
}

// charts asks the charts of one target that have not been asked yet and
// returns how many are done, which lag and which failed.
func charts(ctx context.Context, t Target, locals []string, changeID string) (int, []string, []string, error) {
	repos, err := t.Cluster.List(ctx, "source.toolkit.fluxcd.io/v1", "helmrepositories")
	if err != nil {
		return 0, nil, nil, fmt.Errorf("cannot list helmrepositories: %w", err)
	}
	flipped := map[string]bool{}
	for _, r := range repos {
		for _, l := range locals {
			if field(r, "spec", "type") == "oci" && host(fmt.Sprint(field(r, "spec", "url"))) == l {
				flipped[objectName(r)] = true
			}
		}
	}
	list, err := t.Cluster.List(ctx, "source.toolkit.fluxcd.io/v1", "helmcharts")
	if err != nil {
		return 0, nil, nil, fmt.Errorf("cannot list helmcharts: %w", err)
	}
	done := 0
	var lagging, failed []string
	for _, c := range list {
		ns, _ := field(c, "metadata", "namespace").(string)
		if field(c, "spec", "sourceRef", "kind") != "HelmRepository" || !flipped[ns+"/"+fmt.Sprint(field(c, "spec", "sourceRef", "name"))] {
			continue
		}
		name := t.Name + " HelmChart " + objectName(c)
		if field(c, "metadata", "annotations", requestedAt) != changeID {
			path := "/apis/source.toolkit.fluxcd.io/v1/namespaces/" + ns + "/helmcharts/" + fmt.Sprint(field(c, "metadata", "name"))
			if err := t.Cluster.Send(ctx, http.MethodPatch, path, map[string]interface{}{"metadata": map[string]interface{}{
				"annotations": map[string]interface{}{requestedAt: changeID}}}); err != nil {
				return 0, nil, nil, fmt.Errorf("ask %s for a reconcile: %w", objectName(c), err)
			}
		}
		s, msg := condition(c, "Ready")
		switch handled := field(c, "status", "lastHandledReconcileAt") == changeID; {
		case handled && s == "True":
			done++
		case handled && s == "False":
			failed = append(failed, name+": "+msg)
		default:
			lagging = append(lagging, fmt.Sprintf("%s: has not handled reconcile request %s (Ready is %s)", name, changeID, orNone(s)))
		}
	}
	return done, lagging, failed, nil
}
