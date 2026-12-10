package suite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SVC-G02, the capability swap (SVC-290): one consumer of object-storage
// v1 is installed on the in-cluster implementation bp-object-bucket, moved to
// the managed implementation bp-object-bucket-managed, and moved back.
//
// A move is a change of the Context's provider in Git: the check commits it to
// the Organization's intent repository (<org>/catalyst-tenant), in two commits,
// so that the consumer is never left without a binding:
//
//  1. the Context, at the next epoch of the binding path, goes to a new
//     Application of the new implementation, and the consumer's binding names
//     that path; the old Application still holds the Context at the old path;
//  2. once the new provider has written the binding at the new path and the
//     consumer's function test passes on it, the Context leaves the old
//     Application.
//
// One binding path has one writer: the install route gives each provider
// Application of a Context a path at an epoch of its own, never reused, and a
// writer creates its binding only where none is, with OpenBao's check-and-set
// at version 0, a key provider naming its implementation, and deletes every
// version of it when its Context leaves. The check reads the provider key of
// each path through OpenBao with the workload role of the Organization, and
// writes once, as the producer role of the bindings and with check-and-set at
// version 0, on a path that holds a binding. It wants:
//
//   - the binding at the first path written by the in-cluster implementation
//     and, after each move, the binding at the new path written by the new
//     implementation, the consumer bound to a Context of it at that path, and
//     the consumer's function test, which runs the object-storage-v1 probe on
//     the keys mounted at /bindings/objects, passing in a revision newer than
//     the one before the move: the consumer reads the new provider's binding
//     at the new path;
//   - on each of these paths, the second write refused by OpenBao and the
//     binding still the one its provider wrote;
//   - after the second commit, the old holder Ready at its generation (the
//     in-cluster chart removes a Context in an upgrade), no ObjectBucket of the
//     Context left for the managed implementation, no version left at the old
//     path, and the binding at the new path still the new implementation's;
//   - at every sample from the first commit to the end of the move, the old
//     path holding the old implementation's binding or the new path the new
//     implementation's, never neither, and no path holding a binding another
//     writer wrote.
//
// The check writes two commits per move to the Organization's intent
// repository; the Organization is removed at the end when it was created.
const svcSwapID = "SVC-G02"

const (
	svcSwapOrg       = "gate-svc-g02"
	svcSwapApp       = "svc-g02"
	svcSwapConsumer  = "bp-capability-probe"
	svcSwapAlias     = "objects"
	svcSwapInCluster = "bp-object-bucket"
	svcSwapManaged   = "bp-object-bucket-managed"
	svcSwapApps      = "applications.apps.openova.io"
	svcSwapReleases  = "helmreleases.helm.toolkit.fluxcd.io"
	svcSwapBuckets   = "objectbuckets.compose.openova.io"
	svcSwapBlueprint = "blueprints.catalyst.openova.io"
	// svcSwapContext selects the ObjectBuckets bp-object-bucket-managed
	// renders for the Contexts of alias objects of the Organization.
	svcSwapContext = "catalyst.openova.io/context-namespace=" + svcSwapOrg + ",catalyst.openova.io/context-alias=" + svcSwapAlias

	// In catalyst-api, with its Git host and token, svcSwapRead reads the file
	// $1 of the Organization's intent repository on main and svcSwapWrite
	// commits the change on stdin to it; each prints the answer, then a line
	// with the HTTP status.
	svcSwapRead  = `curl -sS -w '\n%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + svcSwapOrg + "/" + intentRepoName + `/contents/$1?ref=main"`
	svcSwapWrite = `curl -sS -w '\n%{http_code}' -X POST -H "Authorization: token $CATALYST_GITEA_TOKEN" -H 'Content-Type: application/json' --data-binary @- "$CATALYST_GITEA_URL/api/v1/repos/` + svcSwapOrg + "/" + intentRepoName + `/contents"`

	// svcSwapBaoLogin, in the OpenBao server, logs in through the role $role
	// with the service account token $jwt; a login that fails prints one line
	// "login ...". svcSwapBaoRevoke revokes the token; a revoke that fails
	// prints a last line "revoke ...".
	svcSwapBaoLogin = `token=$(bao write -field=token auth/kubernetes/login role="$role" jwt="$jwt" 2>&1) || { echo "login $(echo "$token" | tr '\n' ' ' | cut -c1-200)"; exit 0; }
export BAO_TOKEN="$token"
`
	svcSwapBaoRevoke = `out=$(bao token revoke -self 2>&1) || echo "revoke $(echo "$out" | tr '\n' ' ' | cut -c1-200)"
`
	// svcSwapBaoRead prints for each path of "$@" one line: "ok <provider>",
	// "absent" (no version at the path), "nokey" (a version without a key
	// provider, or a deleted version whose metadata is left), "denied" or
	// "error ...".
	svcSwapBaoRead = svcSwapBaoLogin + `for p in "$@"; do
  if out=$(bao kv get -mount=mounted -field=provider "$p" 2>&1); then echo "ok $out"
  else case "$out" in
    *"No value found"*) echo absent ;;
    *"not present in secret"*|*"No data found"*) echo nokey ;;
    *"Code: 403"*) echo denied ;;
    *) echo "error $(echo "$out" | tr '\n' ' ' | cut -c1-200)" ;;
  esac; fi
done
` + svcSwapBaoRevoke
	// svcSwapBaoWrite writes a binding at $1 with check-and-set at version 0,
	// the write of every writer of a binding, and prints one line: "refused"
	// (the path holds a version), "written", "denied" or "error ...".
	svcSwapBaoWrite = svcSwapBaoLogin + `if out=$(bao kv put -mount=mounted -cas=0 "$1" provider=` + svcSwapID + ` 2>&1); then echo written
else case "$out" in
  *"check-and-set parameter did not match the current version"*) echo refused ;;
  *"Code: 403"*) echo denied ;;
  *) echo "error $(echo "$out" | tr '\n' ' ' | cut -c1-200)" ;;
esac; fi
` + svcSwapBaoRevoke

	// svcSwapProducer is the producer identity of the bindings (bp-openbao,
	// producers): role producer-binding, the service account object-bucket of
	// the SeaweedFS namespace.
	svcSwapProducerRole, svcSwapProducerNS, svcSwapProducerSA = "producer-binding", "seaweedfs", "object-bucket"
	// svcSwapNoProvider stands for a binding that holds no key provider.
	svcSwapNoProvider = "(no key provider)"
)

// svcSwapPath is the consumer's binding path, at any epoch.
var svcSwapPath = regexp.MustCompile(`^mounted/data/` + svcSwapOrg + `/shared/binding-` + svcSwapAlias + `/e[1-9][0-9]*$`)

type svcSwapWaits struct{ moved, proof, every time.Duration }

var svcSwapDefaultWaits = svcSwapWaits{moved: 15 * time.Minute, proof: 15 * time.Minute, every: 10 * time.Second}

// svcSwapFile is one change of a commit: op create, update or delete; sha is
// the blob read, for an update or a delete.
type svcSwapFile struct {
	op, path, sha string
	content       map[string]any
}

// svcSwapGit reads and commits the files of the Organization's intent
// repository on main.
type svcSwapGit interface {
	read(ctx context.Context, region kube.Region, path string) (doc map[string]any, sha string, err error)
	commit(ctx context.Context, region kube.Region, message string, files ...svcSwapFile) (sha string, err error)
}

type svcSwapCheck struct {
	kubectl kubectlFunc
	ensure  func(ctx context.Context, cc *CheckContext, slug string) error
	install func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any, backing []map[string]any) error
	remove  func(ctx context.Context, cc *CheckContext, slug string) error
	git     svcSwapGit
	// providers returns the key provider of the binding at each path, ""
	// when the path holds no version and svcSwapNoProvider when its binding
	// holds no key provider.
	providers func(ctx context.Context, region kube.Region, paths ...string) (map[string]string, error)
	// overwrite writes a binding at path as the producer of the bindings, with
	// check-and-set at version 0, and answers "refused" or "written".
	overwrite func(ctx context.Context, region kube.Region, path string) (string, error)
	waits     svcSwapWaits
}

func init() {
	bao := svcSwapBao{kubectl: kube.Region.Run}
	RegisterCheck(svcSwapCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization, install: InstallBlueprintBacked, remove: RemoveOrganization,
		git: svcSwapGitHost{kubectl: kube.Region.Run}, providers: bao.providers, overwrite: bao.overwrite, waits: svcSwapDefaultWaits})
}

func (svcSwapCheck) ID() string { return svcSwapID }

// svcSwapBacking is the backing element that binds the alias to a new
// instance of the implementation impl.
func svcSwapBacking(impl string) []map[string]any {
	return []map[string]any{{"capability": "object-storage", "alias": svcSwapAlias, "implementation": impl, "mode": "create"}}
}

// svcSwapState is what one step leaves the next: the provider Application
// that holds the consumer's Context and its binding path, during a move the
// new holder and path, and the newest revision of each HelmRelease of the
// consumer.
type svcSwapState struct {
	holder, path, newHolder, next string
	revisions                     map[string]int
}

// svcSwapIntent is the file of an Application in the intent repository.
func svcSwapIntent(app string) string { return "intent/applications/" + app + ".yaml" }

func (c svcSwapCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, svcSwapID, n, name, fn)
	}
	tried := false
	at := &svcSwapState{}
	ok := step("an Application "+svcSwapApp+" of "+svcSwapConsumer+" whose alias "+svcSwapAlias+" is backed by a new "+svcSwapInCluster+" is Ready in Organization "+svcSwapOrg, func(ev Evidence) error {
		tried = true
		if err := c.ensure(ctx, cc, svcSwapOrg); err != nil {
			return err
		}
		ev["organization"], ev["application"], ev["blueprint"], ev["backing"] = svcSwapOrg, svcSwapApp, svcSwapConsumer, svcSwapBacking(svcSwapInCluster)
		return c.install(ctx, cc, svcSwapOrg, svcSwapConsumer, svcSwapApp, nil, svcSwapBacking(svcSwapInCluster))
	})
	ok = ok && step("the function test of "+svcSwapApp+" passes on its binding, a Context of "+svcSwapInCluster+" whose binding "+svcSwapInCluster+" wrote; a second write there is refused", func(ev Evidence) error {
		return c.served(ctx, region, ev, at)
	})
	for _, m := range []struct{ from, to string }{{svcSwapInCluster, svcSwapManaged}, {svcSwapManaged, svcSwapInCluster}} {
		ok = ok && step("a commit gives the Context of "+svcSwapApp+" to a new Application of "+m.to+" at the next epoch and binds "+svcSwapApp+" to it", func(ev Evidence) error {
			return c.move(ctx, region, ev, at, m.from, m.to)
		})
		ok = ok && step(m.to+" wrote the binding at the new path, a second write there is refused, and the function test of "+svcSwapApp+" passes on it, with a binding at every sample", func(ev Evidence) error {
			return c.switched(ctx, region, ev, at, m.from, m.to)
		})
		ok = ok && step("a commit takes the Context from "+m.from+": the old path is gone, the binding of "+m.to+" at the new path is kept, with a binding at every sample", func(ev Evidence) error {
			return c.release(ctx, region, ev, at, m.from, m.to)
		})
	}
	if tried {
		step("the Organization "+svcSwapOrg+" is removed", func(ev Evidence) error {
			ev["organization"] = svcSwapOrg
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
			defer cancel()
			return c.remove(cleanup, cc, svcSwapOrg)
		})
	}
	return nil
}

// served waits until the consumer's binding is a Context of the in-cluster
// implementation whose binding it wrote, wants a second write there refused,
// then wants the function test to pass.
func (c svcSwapCheck) served(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState) error {
	if _, err := poll(ctx, c.waits.moved, c.waits.every, func() (bool, string, error) {
		holder, path, pending, err := c.bound(ctx, region, ev, svcSwapInCluster, svcSwapManaged, false)
		if err != nil || pending != "" {
			return false, pending, err
		}
		providers, err := c.providers(ctx, region, path)
		if err != nil {
			return false, err.Error(), nil
		}
		ev["providers"] = providers
		if pending, err := svcSwapProvidedBy(providers[path], path, svcSwapInCluster); err != nil || pending != "" {
			return false, pending, err
		}
		at.holder, at.path = holder, path
		return true, "", nil
	}); err != nil {
		return err
	}
	if err := c.held(ctx, region, ev, at.path, svcSwapInCluster); err != nil {
		return err
	}
	return c.proof(ctx, region, ev, at, nil)
}

// svcSwapProvidedBy says why the binding at path is not the one impl wrote
// yet, or fails when another writer wrote it.
func svcSwapProvidedBy(provider, path, impl string) (string, error) {
	switch {
	case provider == "":
		return fmt.Sprintf("no binding at %s yet", path), nil
	case provider != impl:
		return "", fmt.Errorf("the binding at %s was written by %q; want %s", path, provider, impl)
	}
	return "", nil
}

// held writes once more on path, which holds the binding impl wrote: as the
// producer of the bindings, with check-and-set at version 0, the write every
// writer of a binding makes. It fails when OpenBao accepts the write, and
// wants the binding still the one impl wrote; a write whose answer is not
// measured is retried.
func (c svcSwapCheck) held(ctx context.Context, region kube.Region, ev Evidence, path, impl string) error {
	_, err := poll(ctx, c.waits.moved, c.waits.every, func() (bool, string, error) {
		answer, err := c.overwrite(ctx, region, path)
		if err != nil {
			return false, "the second write on " + path + " is not measured: " + err.Error(), nil
		}
		ev["second_write"] = map[string]string{"path": path, "answer": answer}
		if answer != "refused" {
			return false, "", fmt.Errorf("a second write on %s, which holds the binding of %s, was %s; one binding path has one writer", path, impl, answer)
		}
		providers, err := c.providers(ctx, region, path)
		if err != nil {
			return false, err.Error(), nil
		}
		if got := providers[path]; got != impl {
			return false, "", fmt.Errorf("after the refused write the binding at %s was written by %q; want %s", path, got, impl)
		}
		return true, "", nil
	})
	return err
}

// move is the first commit of a move: the Context at the next epoch on a new
// Application of to, and the consumer's binding at that path.
func (c svcSwapCheck) move(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState, from, to string) error {
	i := strings.LastIndex(at.path, "/e")
	if i < 0 {
		return fmt.Errorf("the binding path %q has no epoch", at.path)
	}
	epoch, err := strconv.Atoi(at.path[i+2:])
	if err != nil {
		return fmt.Errorf("the binding path %q has no epoch", at.path)
	}
	at.next = at.path[:i] + "/e" + strconv.Itoa(epoch+1)
	at.newHolder = svcSwapApp + "-" + svcSwapAlias + "-e" + strconv.Itoa(epoch+1)
	ev["from"], ev["to"], ev["holder"], ev["path"], ev["new_holder"], ev["new_path"] = from, to, at.holder, at.path, at.newHolder, at.next
	consumer, consumerSHA, err := c.git.read(ctx, region, svcSwapIntent(svcSwapApp))
	if err != nil {
		return err
	}
	old, _, err := c.git.read(ctx, region, svcSwapIntent(at.holder))
	if err != nil {
		return err
	}
	out, err := c.kubectl(region, ctx, nil, "get", svcSwapBlueprint, to, "-o", "jsonpath={.spec.version}")
	version := strings.TrimSpace(string(out))
	if err != nil || version == "" {
		return fmt.Errorf("the Blueprint %s has no spec.version: %v", to, err)
	}
	var moved map[string]any
	buckets, _ := kube.Object(old).Get("spec", "parameters", "buckets").([]any)
	for _, b := range buckets {
		if e, ok := b.(map[string]any); ok && svcSwapIsContext(e) {
			moved = svcSwapCopy(e)
		}
	}
	if moved == nil {
		return fmt.Errorf("the file %s holds no Context of %s", svcSwapIntent(at.holder), svcSwapApp)
	}
	binding, _ := moved["binding"].(map[string]any)
	if binding == nil {
		binding = map[string]any{}
	}
	binding["path"] = at.next
	moved["binding"] = binding
	spec, _ := old["spec"].(map[string]any)
	spec = svcSwapCopy(spec)
	spec["blueprintRef"] = map[string]any{"name": to, "version": version}
	spec["parameters"] = map[string]any{"buckets": []any{moved}}
	labels := map[string]any{}
	if l, ok := kube.Object(old).Get("metadata", "labels").(map[string]any); ok {
		for k, v := range l {
			switch v {
			case from:
				v = to
			case at.holder:
				v = at.newHolder
			}
			labels[k] = v
		}
	}
	holder := map[string]any{"apiVersion": old["apiVersion"], "kind": old["kind"],
		"metadata": map[string]any{"name": at.newHolder, "namespace": svcSwapOrg, "labels": labels}, "spec": spec}
	bind, ok := kube.Object(consumer).Get("spec", "parameters", "bindings", svcSwapAlias).(map[string]any)
	if !ok {
		return fmt.Errorf("the file %s has no binding %s", svcSwapIntent(svcSwapApp), svcSwapAlias)
	}
	bind["path"] = at.next
	sha, err := c.git.commit(ctx, region, fmt.Sprintf("SVC-G02: the Context of %s at %s on %s, an Application of %s", svcSwapApp, at.next, at.newHolder, to),
		svcSwapFile{op: "create", path: svcSwapIntent(at.newHolder), content: holder},
		svcSwapFile{op: "update", path: svcSwapIntent(svcSwapApp), sha: consumerSHA, content: consumer})
	ev["commit"] = sha
	return err
}

// switched waits until to has written the binding at the new path and the
// consumer is bound to the new holder there, wants a second write there
// refused, then wants a newer function test to pass; every sample wants the
// binding of from at the old path or the one of to at the new path.
func (c svcSwapCheck) switched(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState, from, to string) error {
	if _, err := poll(ctx, c.waits.moved, c.waits.every, func() (bool, string, error) {
		providers, pending, err := c.sample(ctx, region, ev, at, from, to)
		if err != nil || pending != "" {
			return false, pending, err
		}
		if pending, err := svcSwapProvidedBy(providers[at.next], at.next, to); err != nil || pending != "" {
			return false, pending, err
		}
		holder, path, pending, err := c.bound(ctx, region, ev, to, from, true)
		if err != nil || pending != "" {
			return false, pending, err
		}
		if holder != at.newHolder || path != at.next {
			return false, "", fmt.Errorf("%s is bound through %s at %s; want %s at %s", svcSwapApp, holder, path, at.newHolder, at.next)
		}
		return true, "", nil
	}); err != nil {
		return err
	}
	if err := c.held(ctx, region, ev, at.next, to); err != nil {
		return err
	}
	return c.proof(ctx, region, ev, at, func() error {
		_, _, err := c.sample(ctx, region, ev, at, from, to)
		return err
	})
}

// release is the second commit of a move: the Context leaves the old holder.
// It waits until the old holder has applied the removal and the old path holds
// no version, and fails when the binding of to at the new path is gone or
// replaced.
func (c svcSwapCheck) release(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState, from, to string) error {
	old, sha, err := c.git.read(ctx, region, svcSwapIntent(at.holder))
	if err != nil {
		return err
	}
	params, _ := kube.Object(old).Get("spec", "parameters").(map[string]any)
	buckets, _ := params["buckets"].([]any)
	kept := []any{}
	for _, b := range buckets {
		if e, ok := b.(map[string]any); ok && svcSwapIsContext(e) {
			continue
		}
		kept = append(kept, b)
	}
	if params == nil || len(kept) == len(buckets) {
		return fmt.Errorf("the file %s holds no Context of %s", svcSwapIntent(at.holder), svcSwapApp)
	}
	params["buckets"] = kept
	commit, err := c.git.commit(ctx, region, fmt.Sprintf("SVC-G02: the Context of %s leaves %s, an Application of %s", svcSwapApp, at.holder, from),
		svcSwapFile{op: "update", path: svcSwapIntent(at.holder), sha: sha, content: old})
	ev["commit"] = commit
	if err != nil {
		return err
	}
	if _, err := poll(ctx, c.waits.moved, c.waits.every, func() (bool, string, error) {
		providers, pending, err := c.sample(ctx, region, ev, at, from, to)
		if err != nil || pending != "" {
			return false, pending, err
		}
		if got := providers[at.next]; got != to {
			return false, "", fmt.Errorf("the removal from %s erased or replaced the binding of %s at %s: its key provider is now %q", from, to, at.next, got)
		}
		holder, path, pending, err := c.bound(ctx, region, ev, to, from, false)
		if err != nil || pending != "" {
			return false, pending, err
		}
		if holder != at.newHolder || path != at.next {
			return false, "", fmt.Errorf("%s is bound through %s at %s; want %s at %s", svcSwapApp, holder, path, at.newHolder, at.next)
		}
		if pending, err := c.removed(ctx, region, ev, at.holder, from); err != nil || pending != "" {
			return false, pending, err
		}
		if got := providers[at.path]; got != "" {
			return false, fmt.Sprintf("the old path %s is not gone: it still holds a version, key provider %s", at.path, got), nil
		}
		return true, "", nil
	}); err != nil {
		return err
	}
	at.holder, at.path, at.newHolder, at.next = at.newHolder, at.next, "", ""
	return nil
}

// sample reads the key provider of the old and the new path. It fails when a
// path holds a binding another writer wrote, or when neither the old path
// holds the binding of from nor the new path the one of to; a read that fails
// is a pending sample.
func (c svcSwapCheck) sample(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState, from, to string) (map[string]string, string, error) {
	providers, err := c.providers(ctx, region, at.path, at.next)
	if err != nil {
		return nil, err.Error(), nil
	}
	ev["providers"] = providers
	samples, _ := ev["samples"].(int)
	ev["samples"] = samples + 1
	for _, p := range []struct{ path, writer string }{{at.path, from}, {at.next, to}} {
		if got := providers[p.path]; got != "" && got != svcSwapNoProvider && got != p.writer {
			return nil, "", fmt.Errorf("the binding at %s was written by %q; want none or %s", p.path, got, p.writer)
		}
	}
	if providers[at.path] != from && providers[at.next] != to {
		return nil, "", fmt.Errorf("neither the binding of %s at %s nor the one of %s at %s is there: %s has no binding", from, at.path, to, at.next, svcSwapApp)
	}
	return providers, "", nil
}

func svcSwapIsContext(e kube.Object) bool {
	return e.Str("name") == svcSwapApp && e.Str("alias") == svcSwapAlias && e.Str("consumer", "namespace") == svcSwapOrg
}

func svcSwapCopy(v map[string]any) map[string]any {
	b, _ := json.Marshal(v)
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return out
}

// bound reads the Applications of the Organization: the consumer binds
// object-storage v1 under its alias at its binding path, exactly one
// Application of to holds a Context of the consumer at that path, and, unless
// moving, none of from does. It returns the holder and the path, or why the
// move is not visible yet.
func (c svcSwapCheck) bound(ctx context.Context, region kube.Region, ev Evidence, to, from string, moving bool) (holder, path, pending string, err error) {
	out, err := c.kubectl(region, ctx, nil, "-n", svcSwapOrg, "get", svcSwapApps, "-o", "json")
	if err != nil {
		return "", "", err.Error(), nil
	}
	var list struct {
		Items []kube.Object `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return "", "", "", fmt.Errorf("the Applications of %s are not JSON: %v", svcSwapOrg, err)
	}
	var consumer kube.Object
	holders := map[string][]string{}
	contexts := map[string]kube.Object{}
	for _, a := range list.Items {
		if a.Name() == svcSwapApp {
			consumer = a
		}
		blueprint := a.Str("spec", "blueprintRef", "name")
		if blueprint != to && blueprint != from {
			continue
		}
		for _, e := range a.Objects("spec", "parameters", "buckets") {
			if svcSwapIsContext(e) {
				holders[blueprint] = append(holders[blueprint], a.Name())
				contexts[a.Name()] = e
			}
		}
	}
	ev["holders"] = holders
	if consumer == nil {
		return "", "", "", fmt.Errorf("no Application %s in namespace %s", svcSwapApp, svcSwapOrg)
	}
	b, _ := consumer.Get("spec", "parameters", "bindings", svcSwapAlias).(map[string]any)
	bind := kube.Object(b)
	path = bind.Str("path")
	ev["binding"] = b
	if bind.Str("capability") != "object-storage" || bind.Str("contract") != "v1" || bind.Str("mountPath") != "/bindings/"+svcSwapAlias || !svcSwapPath.MatchString(path) {
		return "", "", "", fmt.Errorf("the binding %s of %s is %v; want capability object-storage, contract v1, mountPath /bindings/%s and a path %s", svcSwapAlias, svcSwapApp, b, svcSwapAlias, svcSwapPath)
	}
	switch got := holders[to]; {
	case len(got) > 1:
		return "", "", "", fmt.Errorf("%d Applications of %s hold a Context of %s: %v; want one", len(got), to, svcSwapApp, got)
	case len(got) == 0:
		return "", "", fmt.Sprintf("no Application of %s holds a Context of %s", to, svcSwapApp), nil
	case len(holders[from]) > 0 && !moving:
		return "", "", fmt.Sprintf("%v of %s still hold a Context of %s", holders[from], from, svcSwapApp), nil
	}
	holder = holders[to][0]
	e := contexts[holder]
	ev["holder"], ev["context"] = holder, map[string]any(e)
	if e.Str("capability") != "object-storage" || e.Str("contract") != "v1" || e.Str("binding", "path") != path {
		return "", "", "", fmt.Errorf("the Context %s of %s names capability %q contract %q path %q; want object-storage, v1 and %s", svcSwapApp, holder, e.Str("capability"), e.Str("contract"), e.Str("binding", "path"), path)
	}
	return holder, path, "", nil
}

// removed says why the previous holder, an Application of from, has not
// applied the removal of the consumer's Context yet, or "" when it has: each
// of its HelmReleases is Ready at its generation and, for the managed
// implementation, no ObjectBucket of the Context is left.
func (c svcSwapCheck) removed(ctx context.Context, region kube.Region, ev Evidence, holder, from string) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", svcSwapOrg, "get", svcSwapReleases, "-l", secAppAppLabel+"="+holder, "-o", "json")
	if err != nil {
		return err.Error(), nil
	}
	var releases struct {
		Items []kube.Object `json:"items"`
	}
	if err := json.Unmarshal(out, &releases); err != nil {
		return "", fmt.Errorf("the HelmReleases of %s are not JSON: %v", holder, err)
	}
	if len(releases.Items) == 0 {
		return fmt.Sprintf("no HelmRelease labelled %s=%s: the removal of the Context is not measured", secAppAppLabel, holder), nil
	}
	for _, hr := range releases.Items {
		gen, seen := hr.Int("metadata", "generation"), hr.Int("status", "observedGeneration")
		status, _, message, _ := hr.Condition("Ready")
		switch {
		case hr.Str("metadata", "deletionTimestamp") != "":
			return hr.Name() + " is being deleted", nil
		case gen != seen:
			return fmt.Sprintf("%s has applied generation %d of %d", hr.Name(), seen, gen), nil
		case status != "True":
			return fmt.Sprintf("%s is not Ready: %s", hr.Name(), nonEmpty(message, "no Ready condition")), nil
		}
	}
	if from != svcSwapManaged {
		return "", nil
	}
	out, err = c.kubectl(region, ctx, nil, "get", svcSwapBuckets, "-A", "-l", svcSwapContext, "-o", "json")
	if err != nil {
		return err.Error(), nil
	}
	var buckets struct {
		Items []kube.Object `json:"items"`
	}
	if err := json.Unmarshal(out, &buckets); err != nil {
		return "", fmt.Errorf("the ObjectBuckets of %s are not JSON: %v", svcSwapOrg, err)
	}
	if len(buckets.Items) > 0 {
		left := buckets.Items[0]
		ev["left_bucket"] = left.Namespace() + "/" + left.Name()
		return fmt.Sprintf("the ObjectBucket %s/%s of the Context is still there", left.Namespace(), left.Name()), nil
	}
	return "", nil
}

// proof waits until every HelmRelease of the consumer has a function test
// result in a revision newer than the one in at, and wants each to pass;
// sample, when set, runs at each poll and fails the proof. It leaves the
// revisions in at.
func (c svcSwapCheck) proof(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState, sample func() error) error {
	results, revisions := map[string]string{}, map[string]int{}
	ev["function_tests"], ev["revisions"] = results, revisions
	_, err := poll(ctx, c.waits.proof, c.waits.every, func() (bool, string, error) {
		if sample != nil {
			if err := sample(); err != nil {
				return false, "", err
			}
		}
		out, err := c.kubectl(region, ctx, nil, "-n", svcSwapOrg, "get", svcSwapReleases, "-l", secAppAppLabel+"="+svcSwapApp, "-o", "json")
		if err != nil {
			return false, err.Error(), nil
		}
		var list struct {
			Items []kube.Object `json:"items"`
		}
		if err := json.Unmarshal(out, &list); err != nil {
			return false, "", fmt.Errorf("the HelmReleases of %s are not JSON: %v", svcSwapApp, err)
		}
		if len(list.Items) == 0 {
			return false, fmt.Sprintf("no HelmRelease labelled %s=%s in namespace %s", secAppAppLabel, svcSwapApp, svcSwapOrg), nil
		}
		pending := ""
		for _, hr := range list.Items {
			revision := 0
			if history := hr.Objects("status", "history"); len(history) > 0 {
				revision = history[0].Int("version")
			}
			revisions[hr.Name()] = revision
			if before, seen := at.revisions[hr.Name()]; seen && revision <= before {
				pending = fmt.Sprintf("%s is at revision %d, not newer than %d before the move", hr.Name(), revision, before)
				continue
			}
			result, why := proofOf(hr)
			results[hr.Name()] = nonEmpty(why, result)
			switch result {
			case proofPass:
			case proofPending:
				pending = hr.Name() + ": " + why
			default:
				return false, "", fmt.Errorf("the function test of %s is %s: %s", hr.Name(), result, why)
			}
		}
		return pending == "", pending, nil
	})
	if err == nil {
		at.revisions = revisions
	}
	return err
}

// svcSwapGitHost reads and commits through catalyst-api, with its Git host
// and token; a file read is decoded from YAML by kubectl on the client side.
type svcSwapGitHost struct{ kubectl kubectlFunc }

func (g svcSwapGitHost) read(ctx context.Context, region kube.Region, path string) (map[string]any, string, error) {
	out, err := g.kubectl(region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", svcSwapRead, "sh", path)
	if err != nil {
		return nil, "", fmt.Errorf("read %s of %s/%s: %v", path, svcSwapOrg, intentRepoName, err)
	}
	answer, status := cldG04Status(out)
	if status != "200" {
		return nil, "", fmt.Errorf("read %s of %s/%s: HTTP %s %s", path, svcSwapOrg, intentRepoName, status, cldG04Short(answer))
	}
	var file struct {
		Content string `json:"content"`
		SHA     string `json:"sha"`
	}
	if err := json.Unmarshal(answer, &file); err != nil || file.SHA == "" {
		return nil, "", fmt.Errorf("read %s: the answer %s has no content and sha", path, cldG04Short(answer))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return nil, "", fmt.Errorf("read %s: the content is not base64: %v", path, err)
	}
	asJSON, err := g.kubectl(region, ctx, bytes.NewReader(raw), "create", "--dry-run=client", "-o", "json", "-f", "-")
	if err != nil {
		return nil, "", fmt.Errorf("read %s: not an object: %v", path, err)
	}
	doc := map[string]any{}
	if err := json.Unmarshal(asJSON, &doc); err != nil {
		return nil, "", fmt.Errorf("read %s: %v", path, err)
	}
	return doc, file.SHA, nil
}

func (g svcSwapGitHost) commit(ctx context.Context, region kube.Region, message string, files ...svcSwapFile) (string, error) {
	type change struct {
		Operation string `json:"operation"`
		Path      string `json:"path"`
		Content   string `json:"content,omitempty"`
		SHA       string `json:"sha,omitempty"`
	}
	req := struct {
		Branch  string   `json:"branch"`
		Message string   `json:"message"`
		Files   []change `json:"files"`
	}{Branch: "main", Message: message}
	for _, f := range files {
		ch := change{Operation: f.op, Path: f.path, SHA: f.sha}
		if f.content != nil {
			doc, err := json.MarshalIndent(f.content, "", "  ")
			if err != nil {
				return "", err
			}
			ch.Content = base64.StdEncoding.EncodeToString(append(doc, '\n'))
		}
		req.Files = append(req.Files, ch)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	out, err := g.kubectl(region, ctx, bytes.NewReader(body), "-n", "catalyst-system", "exec", "-i", "deploy/catalyst-api", "--", "sh", "-c", svcSwapWrite)
	if err != nil {
		return "", fmt.Errorf("commit to %s/%s: %v", svcSwapOrg, intentRepoName, err)
	}
	answer, status := cldG04Status(out)
	var done struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if status != "201" || json.Unmarshal(answer, &done) != nil || done.Commit.SHA == "" {
		return "", fmt.Errorf("commit to %s/%s: HTTP %s %s", svcSwapOrg, intentRepoName, status, cldG04Short(answer))
	}
	return done.Commit.SHA, nil
}

// svcSwapBao calls OpenBao in a running server pod: it reads the key provider
// of bindings with a token of the Organization's default service account and
// the workload role, whose policy reads mounted/data/<org>/shared/*, and
// writes a binding with a token of the producer's service account and the
// producer role, whose policy creates below mounted/data/+/shared/binding-*
// and reads no value.
type svcSwapBao struct{ kubectl kubectlFunc }

func (b svcSwapBao) providers(ctx context.Context, region kube.Region, paths ...string) (map[string]string, error) {
	lines, err := b.run(ctx, region, svcSwapOrg, "default", "workload", svcSwapBaoRead, paths...)
	if err != nil {
		return nil, err
	}
	return svcSwapProviders(lines, paths)
}

func (b svcSwapBao) overwrite(ctx context.Context, region kube.Region, path string) (string, error) {
	lines, err := b.run(ctx, region, svcSwapProducerNS, svcSwapProducerSA, svcSwapProducerRole, svcSwapBaoWrite, path)
	return svcSwapWritten(lines, err, path)
}

// run logs in through role with a token of the service account ns/sa, runs
// script on args, one line of answer per arg (svcSwapBaoWrite: one in all), and
// returns the lines; a failed login or revoke is an error, the lines before a
// failed revoke are returned with it.
func (b svcSwapBao) run(ctx context.Context, region kube.Region, ns, sa, role, script string, args ...string) ([]string, error) {
	out, err := b.kubectl(region, ctx, nil, "-n", secScopeBaoNS, "get", "pods", "-l", secScopeBaoPods, "--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil, fmt.Errorf("the OpenBao pods: %v", err)
	}
	pods := strings.Fields(string(out))
	if len(pods) == 0 {
		return nil, errors.New("no running OpenBao pod")
	}
	out, err = b.kubectl(region, ctx, nil, "-n", ns, "create", "token", sa, "--duration=10m", "--audience=openbao")
	jwt := strings.TrimSpace(string(out))
	if err != nil || strings.Count(jwt, ".") != 2 {
		return nil, fmt.Errorf("no token of %s/%s: %v", ns, sa, err)
	}
	head := "role=" + shellQuote(role) + "\njwt=" + shellQuote(jwt) + "\nset --"
	for _, a := range args {
		head += " " + shellQuote(strings.TrimPrefix(a, "mounted/data/"))
	}
	out, err = b.kubectl(region, ctx, strings.NewReader(head+"\n"+script), "-n", secScopeBaoNS, "exec", "-i", pods[0], "-c", secScopeBaoTarget, "--", "sh", "-s")
	if err != nil {
		return nil, fmt.Errorf("the OpenBao call in %s: %v", pods[0], err)
	}
	return svcSwapLines(out, role)
}

// svcSwapLines splits an answer of svcSwapBaoLogin ... svcSwapBaoRevoke.
func svcSwapLines(out []byte, role string) ([]string, error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if strings.HasPrefix(lines[0], "login ") {
		return nil, fmt.Errorf("the role %s cannot log in to OpenBao: %s", role, strings.TrimPrefix(lines[0], "login "))
	}
	if last := lines[len(lines)-1]; strings.HasPrefix(last, "revoke ") {
		return lines[:len(lines)-1], fmt.Errorf("the token of the role %s was not revoked: %s", role, strings.TrimPrefix(last, "revoke "))
	}
	return lines, nil
}

// svcSwapProviders parses the lines of svcSwapBaoRead, one per path.
func svcSwapProviders(lines, paths []string) (map[string]string, error) {
	if len(lines) != len(paths) {
		return nil, fmt.Errorf("OpenBao answered %d lines for %d paths: %q", len(lines), len(paths), lines)
	}
	providers := map[string]string{}
	for i, p := range paths {
		switch line := lines[i]; {
		case line == "absent":
			providers[p] = ""
		case line == "nokey":
			providers[p] = svcSwapNoProvider
		case strings.HasPrefix(line, "ok ") && strings.TrimSpace(line[3:]) != "":
			providers[p] = strings.TrimSpace(line[3:])
		case line == "denied":
			return nil, fmt.Errorf("the workload role of %s may not read %s", svcSwapOrg, p)
		default:
			return nil, fmt.Errorf("the key provider of %s: %s", p, line)
		}
	}
	return providers, nil
}

// svcSwapWritten parses the answer of svcSwapBaoWrite on path: "refused" or
// "written". A write OpenBao accepted is "written" even when the revoke
// after it failed: the path holds a version more.
func svcSwapWritten(lines []string, err error, path string) (string, error) {
	if len(lines) == 1 && lines[0] == "written" {
		return "written", nil
	}
	switch {
	case err != nil:
		return "", err
	case len(lines) != 1:
		return "", fmt.Errorf("OpenBao answered %d lines for the write on %s: %q", len(lines), path, lines)
	case lines[0] == "refused":
		return "refused", nil
	case lines[0] == "denied":
		return "", fmt.Errorf("the role %s may not write %s", svcSwapProducerRole, path)
	}
	return "", fmt.Errorf("the write on %s: %s", path, lines[0])
}
