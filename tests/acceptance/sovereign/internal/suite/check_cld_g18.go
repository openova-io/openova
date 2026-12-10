package suite

// Check CLD-G18: one object bucket of a cloud pack, made, bound and deleted
// through the Git path a sovereign-admin uses (CLD-221).
//
// The check commits an ObjectBucket (the definition of bp-crossplane-claims,
// platform/crossplane-claims/chart/templates/xrds/objectbucket.yaml) to the
// region's folder of the Sovereign's Git host, rendered from the pack's own
// template infra/providers/<pack>/workspaces/objectbucket.yaml, exactly as
// check CLD-G04 commits a node pool. The definition's default Composition makes
// one unit Workspace of infra/providers/<pack>/day2/objectbucket, which makes
// the bucket and its key and writes the binding of contract object-storage v1
// (platform/_capabilities/object-storage.yaml) to OpenBao at spec.binding.path.
//
// The binding is for a namespace the check makes, g18-<run>: its service
// account reads the binding through OpenBao as every workload does (role
// workload, audience openbao), and the capability probe of the contract
// (core/cmd/capability-probe, probe object-storage-v1) reads the keys as files
// mounted by the Secrets Store CSI driver and puts, gets and deletes one
// object in the bucket with them. An anonymous request for the bucket is
// refused (403). The removal commit deletes the ObjectBucket: the Workspace,
// the binding and the bucket are gone (the binding absent from OpenBao, an
// anonymous request answered 404, no such bucket).
//
// The local pack has no object bucket module (infra/providers/local/profile.yaml:
// a local Sovereign's buckets are the SeaweedFS buckets of bp-object-bucket), so on a
// local Sovereign step 1 fails with that reason and nothing is made.
//
// The steps:
//
//  1. read the inputs: the Sovereign's pack and domain, the folder of the
//     region, the pack's template, the definition's default Composition and
//     its one Workspace module, the keys of the contract and a free name;
//  2. make the namespace and its service account and commit the
//     ObjectBucket; the ObjectBucket and its Workspace become Synced and
//     Ready, the status names the bucket, the endpoint and the binding path,
//     and the namespace's service account reads the binding;
//  3. the capability probe, with the binding mounted from OpenBao, puts, gets
//     and deletes an object in the bucket;
//  4. an anonymous request for the bucket is answered 403;
//  5. commit the removal; the ObjectBucket and the Workspace are gone, the
//     binding is absent and an anonymous request is answered 404;
//  6. delete the namespace.
//
// Steps 5 and 6 run whenever the commit, or the namespace, was made, so a
// failed step leaves nothing behind.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/retry"
)

const cldG18ID = "CLD-G18"

const (
	cldG18Buckets  = "objectbuckets.compose.openova.io"
	cldG18Kind     = "ObjectBucket"
	cldG18Alias    = "g18"
	cldG18SA       = "g18"
	cldG18Mount    = "/bindings/g18"
	cldG18Provider = "bp-object-bucket-managed"
	cldG18Pull     = "ghcr-pull"
	cldG18Probe    = "object-storage-v1"
	cldG18Contract = "platform/_capabilities/object-storage.yaml"
	cldG18Version  = "v1"
	cldG18Prefix   = "mounted/data/"
	cldG18Cleanup  = 2 * time.Minute
	cldG18Deadline = 300
	cldG18Class    = "compose.openova.io/workspace-class" // unit: the Workspace admission admits a unit module of the kit only
	cldG18External = "crossplane.io/external-name"

	// cldG18Values holds the image the chart of bp-capability-probe runs; the
	// promote job of the probe's build pins its tag, so step 1 reads it there.
	cldG18Values = "platform/capability-probe/chart/values.yaml"
)

// cldG18Repository and cldG18Tag are a repository of an image reference, with
// no tag or digest, and a tag.
var (
	cldG18Repository = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)
	cldG18Tag        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

var cldG18Steps = [...]string{
	1: "Read the inputs: the pack's object bucket template, the definition's default Composition and its module, the contract keys and a free name",
	2: "Commit an ObjectBucket; it and its unit Workspace become Ready and the consumer namespace reads the binding",
	3: "The capability probe, with the binding mounted from OpenBao, puts, gets and deletes an object in the bucket",
	4: "An anonymous request for the bucket is refused",
	5: "Commit the removal; the Workspace, the binding and the bucket are gone",
	6: "Delete the consumer namespace",
}

// cldG18KeyLine is one key of the list keys of a contract version.
var cldG18KeyLine = regexp.MustCompile(`^        - name: ([a-z][a-z0-9.-]*)$`)

// cldG18Endpoint is the endpoint the module writes: https and a host name.
var cldG18Endpoint = regexp.MustCompile(`^https://[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

type cldG18Check struct {
	kubectl        kubectlFunc
	wait, interval time.Duration
	probe          time.Duration
	git            *retry.Policy
}

func init() {
	RegisterCheck(cldG18Check{kubectl: kube.Region.Run, wait: cldG04Wait, interval: cldG04Interval,
		probe: 6 * time.Minute, git: retry.Default()})
}

func (cldG18Check) ID() string { return cldG18ID }

// cldG18Bucket is what one run makes.
type cldG18Bucket struct {
	provider, fqdn, regionID string
	name, ns, key, path      string
	file, changeID           string // the file and the change it is committed by, named in its annotation
	keys                     []string
	image                    string // the probe's, read from cldG18Values
	made, sent               bool
	bucket, endpoint         string
}

// g04 is check CLD-G04 with this check's kubectl and Git policy: the reads,
// the commit and the removal are the node pool's.
func (c cldG18Check) g04() cldG04Check {
	return cldG04Check{kubectl: c.kubectl, wait: c.wait, interval: c.interval, git: c.git}
}

func (c cldG18Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no checkout of the tree to read the object bucket template from")
	}
	region := cc.Regions[0]
	skip := func(from, to int, reason string) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", cldG18ID, n), cldG18Steps[n], reason)
		}
	}
	p := &cldG18Bucket{}
	if !checkStep(rec, cldG18ID, 1, cldG18Steps[1], func(ev Evidence) (err error) {
		*p, err = c.inputs(ctx, cc.RepoRoot, region, time.Now(), ev)
		return err
	}) {
		skip(2, 6, "step 1 must pass first")
		return nil
	}
	ok := checkStep(rec, cldG18ID, 2, cldG18Steps[2], func(ev Evidence) error { return c.create(ctx, region, p, ev) })
	if ok {
		ok = checkStep(rec, cldG18ID, 3, cldG18Steps[3], func(ev Evidence) error { return c.probeBucket(ctx, region, p, ev) })
		if ok {
			checkStep(rec, cldG18ID, 4, cldG18Steps[4], func(ev Evidence) error { return c.anonymous(ctx, region, p, "403", ev) })
		} else {
			skip(4, 4, "step 3 must pass first")
		}
	} else {
		skip(3, 4, "step 2 must pass first")
	}
	if p.sent {
		checkStep(rec, cldG18ID, 5, cldG18Steps[5], func(ev Evidence) error { return c.removeBucket(ctx, region, p, ev) })
	} else {
		skip(5, 5, "step 2 sent no commit, so there is nothing to remove")
	}
	if p.made {
		checkStep(rec, cldG18ID, 6, cldG18Steps[6], func(ev Evidence) error { return c.deleteNamespace(ctx, region, p, ev) })
	} else {
		skip(6, 6, "step 2 made no namespace")
	}
	return nil
}

// inputs is step 1.
func (c cldG18Check) inputs(ctx context.Context, root string, region kube.Region, now time.Time, ev Evidence) (cldG18Bucket, error) {
	g := c.g04()
	var p cldG18Bucket
	vars, err := g.data(ctx, region, "flux-system", "sovereign-variables")
	if err != nil {
		return p, err
	}
	p.provider, p.fqdn = vars["PROVIDER"], vars["SOVEREIGN_FQDN"]
	ev["provider"], ev["fqdn"] = p.provider, p.fqdn
	if !cldG04Pack.MatchString(p.provider) {
		return p, fmt.Errorf("PROVIDER of ConfigMap flux-system/sovereign-variables is %q, not the name of a provider pack", p.provider)
	}
	if !cldG04FQDN.MatchString(p.fqdn) {
		return p, fmt.Errorf("SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is %q, not a domain name", p.fqdn)
	}
	template := filepath.Join(root, "infra", "providers", p.provider, "workspaces", "objectbucket.yaml")
	raw, err := os.ReadFile(filepath.Clean(template))
	if errors.Is(err, os.ErrNotExist) {
		return p, fmt.Errorf("the pack %s has no object bucket template (infra/providers/%s/workspaces/objectbucket.yaml): it has no unit module day2/objectbucket and no Composition objectbucket-native, and check %s measures a cloud pack only", p.provider, p.provider, cldG18ID)
	}
	if err != nil {
		return p, err
	}
	contract, err := os.ReadFile(filepath.Clean(filepath.Join(root, filepath.FromSlash(cldG18Contract))))
	if err != nil {
		return p, err
	}
	if p.keys, err = cldG18Keys(contract, cldG18Version); err != nil {
		return p, fmt.Errorf("%s: %v", cldG18Contract, err)
	}
	ev["keys"] = p.keys
	values, err := os.ReadFile(filepath.Clean(filepath.Join(root, filepath.FromSlash(cldG18Values))))
	if err != nil {
		return p, err
	}
	if p.image, err = cldG18ProbeImage(values); err != nil {
		return p, fmt.Errorf("%s: %v", cldG18Values, err)
	}
	ev["image"] = p.image
	ks, err := g.object(ctx, region, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return p, err
	}
	folder := ks.Str("spec", "path")
	m := cldG04Folder.FindStringSubmatch(folder)
	if m == nil || m[1] != p.fqdn {
		return p, fmt.Errorf("the Kustomization flux-system/sovereign-region applies %q, want ./clusters/%s/regions/<region-id>", folder, p.fqdn)
	}
	p.regionID = m[2]
	if err := c.module(ctx, region, p.provider, ev); err != nil {
		return p, err
	}
	p.name = cldG18Name(NewRunID(now))
	p.ns = p.name
	p.key = p.ns + "/shared/binding-" + cldG18Alias + "/e1"
	p.path = "clusters/" + p.fqdn + "/regions/" + p.regionID + "/platform/infrastructure/objectbuckets/" + p.name + ".yaml"
	ev["name"], ev["namespace"], ev["binding_path"], ev["path"] = p.name, p.ns, cldG18Prefix+p.key, p.path
	for _, a := range [][]string{
		{"get", cldG18Buckets, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json"},
		{"get", cldG04Workspaces, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json"},
		{"get", "namespace", p.ns, "--ignore-not-found", "-o", "json"},
	} {
		o, err := g.object(ctx, region, a...)
		if err != nil {
			return p, err
		}
		if o != nil {
			return p, fmt.Errorf("the %s %s exists before the check made it", a[1], p.name)
		}
	}
	p.changeID = cldG04ChangeID(now)
	p.file, err = cldG18Render(string(raw), p.name, p.ns, p.changeID)
	if err != nil {
		return p, fmt.Errorf("infra/providers/%s/workspaces/objectbucket.yaml: %v", p.provider, err)
	}
	return p, nil
}

// module checks that the definition's default Composition makes one
// Workspace, of the pack's unit module day2/objectbucket.
func (c cldG18Check) module(ctx context.Context, region kube.Region, provider string, ev Evidence) error {
	g := c.g04()
	xrd, err := g.object(ctx, region, "get", cldG04XRDs, cldG18Buckets, "-o", "json")
	if err != nil {
		return err
	}
	name := xrd.Str("spec", "defaultCompositionRef", "name")
	if name == "" {
		return fmt.Errorf("the definition %s names no default Composition", cldG18Buckets)
	}
	comp, err := g.object(ctx, region, "get", cldG04Compositions, name, "-o", "json")
	if err != nil {
		return err
	}
	if api, kind := comp.Str("spec", "compositeTypeRef", "apiVersion"), comp.Str("spec", "compositeTypeRef", "kind"); api != cldG04API || kind != cldG18Kind {
		return fmt.Errorf("the Composition %s composes %s %s, want %s %s", name, api, kind, cldG04API, cldG18Kind)
	}
	var modules []string
	for _, step := range comp.Objects("spec", "pipeline") {
		for _, r := range step.Objects("input", "resources") {
			base, _ := r.Get("base").(map[string]any)
			if kube.Object(base).Str("kind") == "Workspace" {
				modules = append(modules, kube.Object(base).Str("spec", "forProvider", "module"))
			}
		}
	}
	ev["composition"], ev["modules"] = name, modules
	if len(modules) != 1 {
		return fmt.Errorf("the Composition %s makes %d Workspaces, modules %q; want one", name, len(modules), modules)
	}
	want := regexp.MustCompile(`^git::` + cldG04Address + `//infra/providers/` + regexp.QuoteMeta(provider) + `/day2/objectbucket\?ref=` + cldG04Address + `$`)
	if !want.MatchString(modules[0]) {
		return fmt.Errorf("the Composition %s makes a Workspace of %q, want the module infra/providers/%s/day2/objectbucket of the Sovereign's Git host", name, modules[0], provider)
	}
	return nil
}

// cldG18ProbeImage reads the image of the probe, image.repository and
// image.tag of the values of the chart of bp-capability-probe.
func cldG18ProbeImage(b []byte) (string, error) {
	tree, err := bornLocalYAML(b)
	if err != nil {
		return "", err
	}
	values, _ := tree.(map[string]any)
	image, ok := values["image"].(map[string]any)
	if !ok {
		return "", errors.New("it has no mapping image")
	}
	repo, _ := image["repository"].(string)
	tag, _ := image["tag"].(string)
	if !cldG18Repository.MatchString(repo) {
		return "", fmt.Errorf("image.repository is %q, not the repository of an image", repo)
	}
	if !cldG18Tag.MatchString(tag) {
		return "", fmt.Errorf("image.tag is %q, not a tag of an image", tag)
	}
	return repo + ":" + tag, nil
}

// cldG18Keys reads the keys of one version of a capability contract, in their
// order. The reader is strict: the file's own layout (two spaces an indent)
// and nothing else, so a change of layout fails here instead of reading a
// different list.
func cldG18Keys(b []byte, version string) ([]string, error) {
	var keys []string
	state := 0 // 0 before the version, 1 in it, 2 in its keys
	for n, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.ContainsRune(line, '\t') {
			return nil, fmt.Errorf("line %d holds a tab", n+1)
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case state == 0:
			if line == "    - version: "+version {
				state = 1
			}
		case state == 1 && indent <= 4:
			return nil, fmt.Errorf("contract %s ends at line %d with no list keys", version, n+1)
		case state == 1:
			if line == "      keys:" {
				state = 2
			}
		case indent <= 6:
			return cldG18KeyList(keys, version)
		case indent == 8:
			m := cldG18KeyLine.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("line %d is not \"        - name: <key>\": %q", n+1, line)
			}
			keys = append(keys, m[1])
		}
	}
	if state != 2 {
		return nil, fmt.Errorf("no list keys of contract %s", version)
	}
	return cldG18KeyList(keys, version)
}

func cldG18KeyList(keys []string, version string) ([]string, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("the list keys of contract %s is empty", version)
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			return nil, fmt.Errorf("contract %s names key %s twice", version, k)
		}
		seen[k] = true
	}
	return keys, nil
}

// cldG18Name is the run's ObjectBucket name and namespace: g18-<hhmmss>-<4>
// of the run ID 20060102t150405z-abcd.
func cldG18Name(runID string) string {
	id := strings.ToLower(runID)
	return "g18-" + id[9:15] + "-" + id[17:]
}

// cldG18Render fills the template and adds the label Flux applies by and the
// change ID, as check CLD-G04 does; the result must be an ObjectBucket of
// catalyst-infra with the run's name and binding path.
func cldG18Render(template, name, ns, changeID string) (string, error) {
	const head = "\nmetadata:\n"
	if strings.Count(template, head) != 1 {
		return "", errors.New("the template has not exactly one block metadata")
	}
	file := strings.NewReplacer("__NAME__", name, "__NAMESPACE__", ns, "__ALIAS__", cldG18Alias, "__EPOCH__", "1").Replace(template)
	file = strings.Replace(file, head, head+"  labels:\n    app.kubernetes.io/managed-by: flux\n  annotations:\n    catalyst.openova.io/change-id: \""+changeID+"\"\n", 1)
	if left := cldG04Left.FindString(file); left != "" {
		return "", fmt.Errorf("the template keeps the placeholder %s", left)
	}
	tree, err := bornLocalYAML([]byte(file))
	if err != nil {
		return "", err
	}
	m, ok := tree.(map[string]any)
	if !ok {
		return "", errors.New("the template is not one object")
	}
	o := kube.Object(m)
	want := cldG18Prefix + ns + "/shared/binding-" + cldG18Alias + "/e1"
	switch {
	case o.Str("apiVersion") != cldG04API || o.Str("kind") != cldG18Kind:
		return "", fmt.Errorf("the template is a %s %s, want %s %s", o.Str("apiVersion"), o.Str("kind"), cldG04API, cldG18Kind)
	case o.Name() != name || o.Namespace() != cldG04NS:
		return "", fmt.Errorf("the template names %s/%s, want %s/%s", o.Namespace(), o.Name(), cldG04NS, name)
	case o.Str("spec", "binding", "path") != want:
		return "", fmt.Errorf("the template binds %q, want %q", o.Str("spec", "binding", "path"), want)
	}
	// A template with labels or annotations of its own never comes here: the
	// block added above makes the key twice, which the reader refuses.
	return file, nil
}

// create is step 2.
func (c cldG18Check) create(ctx context.Context, region kube.Region, p *cldG18Bucket, ev Evidence) error {
	if _, err := c.kubectl(region, ctx, nil, "create", "namespace", p.ns); err != nil {
		return err
	}
	p.made = true
	if _, err := c.kubectl(region, ctx, nil, "-n", p.ns, "create", "serviceaccount", cldG18SA); err != nil {
		return err
	}
	id := p.changeID
	ev["change_id"] = id
	change := map[string]string{"operation": "create", "path": p.path, "content": base64.StdEncoding.EncodeToString([]byte(p.file))}
	p.sent = true
	if _, err := c.g04().commit(ctx, region, change, fmt.Sprintf("Create object bucket %s of gate check %s", p.name, cldG18ID), id, ev); err != nil {
		return err
	}
	if err := c.await(ctx, region, p, true, ev); err != nil {
		return err
	}
	return secInjectCheck{kubectl: c.kubectl}.bao(ctx, region, ev, p.ns, cldG18SA, "openbao", "workload", "get", p.key, "", "ok")
}

// await waits until the ObjectBucket and its Workspace are Ready (made) or
// both gone (not made).
func (c cldG18Check) await(ctx context.Context, region kube.Region, p *cldG18Bucket, made bool, ev Evidence) error {
	start, failed := time.Now(), 0
	last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
		ob, err := c.g04().object(ctx, region, "get", cldG18Buckets, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		ws, err := c.g04().object(ctx, region, "get", cldG04Workspaces, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		// Only a bucket at an https endpoint is asked for: the look never sends
		// a request to a host a wrong status names.
		if ob != nil && ob.Str("status", "bucket") != "" && cldG18Endpoint.MatchString(ob.Str("status", "endpoint")) {
			p.bucket, p.endpoint = ob.Str("status", "bucket"), ob.Str("status", "endpoint")
		}
		if !made {
			return ob == nil && ws == nil, fmt.Sprintf("ObjectBucket present=%t, Workspace present=%t%s", ob != nil, ws != nil, cldG18Says(ws)), nil
		}
		state, done := cldG18State(p, ob, ws)
		return done, state, nil
	})
	ev["after"], ev["observed"], ev["failed_reads"] = time.Since(start).Round(time.Second).String(), last, failed
	ev["bucket"], ev["endpoint"] = p.bucket, p.endpoint
	return err
}

// cldG18Says is the Workspace's conditions, which name BucketNotEmpty when the
// cloud refuses to delete a bucket that holds an object.
func cldG18Says(ws kube.Object) string {
	if ws == nil {
		return ""
	}
	s, _ := cldG04Conditions(ws)
	return ", Workspace " + s
}

// cldG18State judges one look at a made ObjectBucket and its Workspace.
func cldG18State(p *cldG18Bucket, ob, ws kube.Object) (string, bool) {
	if ob == nil {
		return "the ObjectBucket is not there yet", false
	}
	obState, obReady := cldG04Conditions(ob)
	if ws == nil {
		return "ObjectBucket " + obState + ", no Workspace yet", false
	}
	wsState, wsReady := cldG04Conditions(ws)
	state := "ObjectBucket " + obState + ", Workspace " + wsState
	want := cldG18Prefix + p.key
	external := cldG04NS + "-" + p.name
	switch {
	case ws.Str("metadata", "labels", cldG04Composite) != p.name:
		return state + fmt.Sprintf("; the Workspace's label %s is %q, want %q", cldG04Composite, ws.Str("metadata", "labels", cldG04Composite), p.name), false
	case ws.Str("metadata", "labels", cldG18Class) != "unit":
		return state + fmt.Sprintf("; the Workspace's label %s is %q, want \"unit\"", cldG18Class, ws.Str("metadata", "labels", cldG18Class)), false
	case ws.Str("metadata", "annotations", cldG18External) != external:
		return state + fmt.Sprintf("; the Workspace's annotation %s is %q, want %q", cldG18External, ws.Str("metadata", "annotations", cldG18External), external), false
	case !obReady || !wsReady:
		return state, false
	case ob.Str("status", "bucket") == "":
		return state + "; status.bucket is empty", false
	case !cldG18Endpoint.MatchString(ob.Str("status", "endpoint")):
		return state + fmt.Sprintf("; status.endpoint %q is not https://<host>", ob.Str("status", "endpoint")), false
	case ob.Str("status", "bindingPath") != want:
		return state + fmt.Sprintf("; status.bindingPath is %q, want %q", ob.Str("status", "bindingPath"), want), false
	}
	return state + fmt.Sprintf("; bucket %s at %s", ob.Str("status", "bucket"), ob.Str("status", "endpoint")), true
}

// probeBucket is step 3: the probe Pod of the contract, its binding mounted
// from OpenBao as every consumer mounts one.
func (c cldG18Check) probeBucket(ctx context.Context, region kube.Region, p *cldG18Bucket, ev Evidence) error {
	phase, line, err := c.runProbe(ctx, region, p.ns, cldG18Objects(p.ns, p.key, p.image, p.keys), ev)
	if err != nil {
		return err
	}
	want := regexp.MustCompile(`^PROBE pass ` + cldG18Probe + ` put, got and deleted object \S+ in bucket ` +
		regexp.QuoteMeta(p.bucket) + ` at ` + regexp.QuoteMeta(p.endpoint) + ` \(provider ` + regexp.QuoteMeta(cldG18Provider) + `\)$`)
	if phase != "Succeeded" || !want.MatchString(line) {
		return fmt.Errorf("the probe Pod ended %s and printed %q, want the probe to put, get and delete an object in bucket %s at %s (provider %s)", phase, line, p.bucket, p.endpoint, cldG18Provider)
	}
	return nil
}

// runProbe makes the probe's objects in the namespace ns once the pull secret
// of ghcr.io is there, waits until the probe Pod ends and gives its phase and
// the line it printed. Checks CLD-G18 and CLD-G19 run their probes by it.
func (c cldG18Check) runProbe(ctx context.Context, region kube.Region, ns, objects string, ev Evidence) (phase, line string, err error) {
	// The pull secret of ghcr.io reaches a new namespace through reflector.
	last, err := poll(ctx, c.probe, c.interval, func() (bool, string, error) {
		out, err := c.kubectl(region, ctx, nil, "-n", ns, "get", "secret", cldG18Pull, "--ignore-not-found", "-o", "name")
		if err != nil {
			return false, "a read failed: " + err.Error(), nil
		}
		return strings.TrimSpace(string(out)) != "", "no Secret " + cldG18Pull + " in " + ns + " yet", nil
	})
	if err != nil {
		return "", "", fmt.Errorf("the pull secret %s did not reach %s: %v (%s)", cldG18Pull, ns, err, last)
	}
	if _, err := c.kubectl(region, ctx, strings.NewReader(objects), "create", "-f", "-"); err != nil {
		return "", "", err
	}
	start := time.Now()
	last, err = poll(ctx, c.probe, c.interval, func() (bool, string, error) {
		pod, err := c.g04().object(ctx, region, "-n", ns, "get", "pod", "probe", "-o", "json")
		if err != nil {
			return false, "a read failed: " + err.Error(), nil
		}
		phase = pod.Str("status", "phase")
		return phase == "Succeeded" || phase == "Failed", "phase " + nonEmpty(phase, "unknown"), nil
	})
	ev["after"], ev["phase"] = time.Since(start).Round(time.Second).String(), phase
	if err != nil {
		return phase, "", fmt.Errorf("the probe Pod did not finish: %v (%s)", err, last)
	}
	out, err := c.kubectl(region, ctx, nil, "-n", ns, "logs", "probe", "-c", "probe")
	if err != nil {
		return phase, "", err
	}
	line = strings.TrimSpace(string(out))
	ev["probe"] = line
	return phase, line, nil
}

// cldG18Objects is the probe's SecretProviderClass, one object per key of the
// contract, and the probe Pod, in the form of the chart of
// bp-capability-probe (platform/capability-probe/chart/templates), of the
// chart's image.
func cldG18Objects(ns, key, image string, keys []string) string {
	return cldG18ProbeObjects(ns, cldG18SA, cldG18Probe, cldG18Mount, cldG18Prefix+key, image, keys)
}

// cldG18ProbeObjects is the SecretProviderClass and the Pod of probe of a
// contract: the Pod runs as the service account sa and mounts every key of
// the binding at secretPath under mount.
func cldG18ProbeObjects(ns, sa, probe, mount, secretPath, image string, keys []string) string {
	var objects strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&objects, "- objectName: %q\n  secretPath: %q\n  secretKey: %q\n", k, secretPath, k)
	}
	spc := map[string]any{"apiVersion": "secrets-store.csi.x-k8s.io/v1", "kind": "SecretProviderClass",
		"metadata": map[string]any{"name": "probe", "namespace": ns},
		"spec": map[string]any{"provider": "openbao", "parameters": map[string]any{
			"openbaoAddress": secInjectBaoAddr, "roleName": "workload", "audience": "openbao", "objects": objects.String()}}}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "probe", "namespace": ns},
		"spec": map[string]any{"serviceAccountName": sa, "restartPolicy": "Never", "activeDeadlineSeconds": cldG18Deadline,
			"terminationGracePeriodSeconds": 1, "automountServiceAccountToken": false, "enableServiceLinks": false,
			"imagePullSecrets": []any{map[string]any{"name": cldG18Pull}},
			"containers": []any{map[string]any{"name": "probe", "image": image,
				"args":            []any{"--probe", probe, "--binding-dir", mount},
				"resources":       map[string]any{"requests": map[string]any{"cpu": "5m", "memory": "16Mi"}, "limits": map[string]any{"cpu": "200m", "memory": "64Mi"}},
				"securityContext": cldG18Security(),
				"volumeMounts":    []any{map[string]any{"name": "binding", "mountPath": mount, "readOnly": true}}}},
			"volumes": []any{map[string]any{"name": "binding", "csi": map[string]any{"driver": "secrets-store.csi.k8s.io", "readOnly": true,
				"volumeAttributes": map[string]any{"secretProviderClass": "probe"}}}}}}
	return cldG18List(spc, pod)
}

// cldG18Security is the container securityContext of the chart of
// bp-capability-probe.
func cldG18Security() map[string]any {
	return map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
		"runAsUser": 65534, "runAsGroup": 65534, "capabilities": map[string]any{"drop": []any{"ALL"}},
		"seccompProfile": map[string]any{"type": "RuntimeDefault"}}
}

// cldG18Look is the Pod that asks for the bucket with no credential.
func cldG18Look(ns string) string {
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "look", "namespace": ns},
		"spec": map[string]any{"restartPolicy": "Never", "terminationGracePeriodSeconds": 1, "activeDeadlineSeconds": 3600,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"containers": []any{map[string]any{"name": "look", "image": secProbeImage, "command": []any{"sleep", "3600"},
				"resources":       map[string]any{"requests": map[string]any{"cpu": "5m", "memory": "16Mi"}, "limits": map[string]any{"cpu": "100m", "memory": "32Mi"}},
				"securityContext": cldG18Security()}}}}
	return cldG18List(pod)
}

func cldG18List(items ...any) string {
	b, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	return string(b)
}

// anonymous asks for the bucket path-style with no credential and compares
// the status of the answer: 403 while the bucket exists, 404 once it is gone.
// The look Pod is made at the first ask and kept for the second. Both asks
// come after the ObjectBucket reported a bucket at an https endpoint: step 4
// runs after step 2 passed, which needs both, and step 5 asks only when the
// bucket was reported.
func (c cldG18Check) anonymous(ctx context.Context, region kube.Region, p *cldG18Bucket, want string, ev Evidence) error {
	look, err := c.g04().object(ctx, region, "-n", p.ns, "get", "pod", "look", "--ignore-not-found", "-o", "json")
	if err != nil {
		return err
	}
	if look == nil {
		if _, err := c.kubectl(region, ctx, strings.NewReader(cldG18Look(p.ns)), "create", "-f", "-"); err != nil {
			return err
		}
	}
	if _, err := c.kubectl(region, ctx, nil, "-n", p.ns, "wait", "--for=condition=Ready", "pod/look", "--timeout=5m"); err != nil {
		return fmt.Errorf("the look Pod is not Ready: %v", err)
	}
	url := p.endpoint + "/" + p.bucket
	ev["url"] = url
	// wget exits 1 on 403 and 404; its answer, printed by -S, is then in the
	// error kubectl returns.
	_, err = c.kubectl(region, ctx, nil, "-n", p.ns, "exec", "look", "-c", "look", "--",
		"wget", "-S", "-q", "-O", "/dev/null", "-T", "20", "--no-check-certificate", url)
	if err == nil {
		ev["status"] = "2xx"
		return fmt.Errorf("an anonymous request for %s succeeded, want %s", url, want)
	}
	all := httpStatusRE.FindAllStringSubmatch(err.Error(), -1)
	if len(all) == 0 {
		return fmt.Errorf("an anonymous request for %s got no HTTP answer: %v", url, err)
	}
	got := all[len(all)-1][1]
	ev["status"] = got
	if got != want {
		return fmt.Errorf("an anonymous request for %s was answered %s, want %s", url, got, want)
	}
	return nil
}

// removeBucket is step 5.
func (c cldG18Check) removeBucket(ctx context.Context, region kube.Region, p *cldG18Bucket, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG04Cleanup)
	defer cancel()
	attempts := 0
	err := c.git.Do(cleanup, func() (retry.Kind, error) {
		attempts++
		return c.removeOnce(cleanup, region, p, ev)
	})
	ev["attempts"] = attempts
	if err != nil {
		return err
	}
	wait := Evidence{}
	ev["wait"] = wait
	if err := c.await(context.WithoutCancel(ctx), region, p, false, wait); err != nil {
		return err
	}
	// Step 5 runs only after a commit was sent, which step 2 sends after it
	// made the namespace, so the service account to read as exists.
	read := Evidence{}
	ev["binding"] = read
	if err := (secInjectCheck{kubectl: c.kubectl}).bao(context.WithoutCancel(ctx), region, read, p.ns, cldG18SA, "openbao", "workload", "get", p.key, "", "absent"); err != nil {
		return err
	}
	if p.bucket == "" {
		// The ObjectBucket never named a bucket at an https endpoint: the
		// Workspace, whose finalizer stays until the destroy has run, is gone, and
		// there is no bucket to ask for.
		ev["anonymous"] = "not asked: the ObjectBucket never reported a bucket at an https endpoint"
		return nil
	}
	ask := Evidence{}
	ev["anonymous"] = ask
	return c.anonymous(context.WithoutCancel(ctx), region, p, "404", ask)
}

// removeOnce deletes the run's file from the Git host, as check CLD-G04
// deletes its node pool: a file that is not there is removed.
func (c cldG18Check) removeOnce(ctx context.Context, region kube.Region, p *cldG18Bucket, ev Evidence) (retry.Kind, error) {
	return c.removeFile(ctx, region, p.path, fmt.Sprintf("Remove object bucket %s of gate check %s", p.name, cldG18ID), ev)
}

// removeFile commits the deletion of the file at path of the Git host with
// the message summary; a file that is not there is removed. Checks CLD-G18
// and CLD-G19 remove their objects by it.
func (c cldG18Check) removeFile(ctx context.Context, region kube.Region, path, summary string, ev Evidence) (retry.Kind, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", cldG04Read, "sh", path)
	if err != nil {
		return cldG04Failed(err), err
	}
	body, status := cldG04Status(out)
	ev["read_status"] = status
	switch status {
	case "404":
		return retry.Final, nil
	case "200":
	default:
		return cldG04Again(status), fmt.Errorf("reading %s, the Git host answers %s: %s", path, status, cldG04Short(body))
	}
	var file struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &file); err != nil || file.SHA == "" {
		return retry.Final, fmt.Errorf("the Git host's answer for %s names no blob: %s", path, cldG04Short(body))
	}
	id := cldG04ChangeID(time.Now())
	ev["change_id"] = id
	_, kind, err := c.g04().commitKind(ctx, region, map[string]string{"operation": "delete", "path": path, "sha": file.SHA}, summary, id, ev)
	return kind, err
}

// deleteNamespace is step 6.
func (c cldG18Check) deleteNamespace(ctx context.Context, region kube.Region, p *cldG18Bucket, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG18Cleanup)
	defer cancel()
	_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", p.ns, "--wait=false", "--ignore-not-found")
	ev["namespace"] = p.ns
	return err
}
