package suite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SVC-G02, a consumer of a shared implementation (SVC-300): one
// consumer of object-storage v1, an Application of bp-capability-probe in the
// Organization's namespace, is installed through the install route with its
// alias reusing the shared bp-object-bucket, the instance kit slot 63 runs for
// every Organization of the Sovereign.
//
// The install route records the decision in one commit of the Organization's
// repository: the consumer's binding names the shared implementation, its
// path and the Context the implementation serves. No Application of the
// implementation is made and the consumer has no dependsOn. The route then
// writes the Organization's section of the implementation's document,
// <instance>-organization-contexts in flux-system, into every region's
// folder; the instance reads it through an optional valuesFrom. The check
// wants, in order:
//
//   - the consumer's binding in intent/applications/<app>.yaml of the
//     Organization's repository: the capability, contract v1, the mount path
//     /bindings/<alias>, the shared implementation, a path
//     mounted/data/<org>/shared/binding-<alias>/e<N>, and a Context naming
//     the consumer, its alias, the Organization's namespace, the shared mode
//     and that path;
//   - in every region, the document's section of the Organization holding that
//     Context, as recorded, once;
//   - the binding at the path written by the shared implementation (the key
//     provider read through OpenBao with the workload role of the
//     Organization), a second write there, as the producer role of the
//     bindings with check-and-set at version 0, refused, the consumer's
//     function test passing on the keys mounted at /bindings/<alias>, no
//     HelmRelease of the consumer with a dependsOn and no Application of the
//     implementation in the Organization's namespace;
//   - the catalogue's read route of the capability for the Organization
//     showing the binding, by the shared implementation at that path, with
//     sectionInPlace true;
//   - the consumer deleted through the Application delete route, which
//     removes its Context from the Organization's section before its record:
//     no region's document then holds the Context.
//
// The Organization is removed at the end when it was created, through the
// Organization delete route, which removes its sections first: no region's
// document then holds anything of the Organization (an empty section is the
// mark of the removal), and the route has answered that nothing of it stands,
// its bucket or database included. An Organization of the same name in the next
// run therefore starts empty, with binding paths of a later epoch. The journey is
// the same for every capability with a shared implementation; an svcSwapCase
// holds what differs. SVC-G02 is svcSwapG02; SVC-G05, PostgreSQL, is in
// check_svc_postgres.go.
const svcSwapID = "SVC-G02"

// svcSwapOrgID is the annotation of an Application file that holds the identity
// of its Organization: absent for an Organization made before there was one.
const svcSwapOrgID = "catalyst.openova.io/organization-id"

const (
	svcSwapOrg      = "gate-svc-g02"
	svcSwapApp      = "svc-g02"
	svcSwapConsumer = "bp-capability-probe"
	svcSwapAlias    = "objects"
	svcSwapShared   = "bp-object-bucket"
	svcSwapApps     = "applications.apps.openova.io"
	svcSwapReleases = "helmreleases.helm.toolkit.fluxcd.io"
	// svcSwapSectionNS holds the documents of the shared implementations.
	svcSwapSectionNS = "flux-system"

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

	// svcSwapProducer is the producer identity of the bindings (bp-openbao,
	// producers): role producer-binding, the service account object-bucket of
	// the SeaweedFS namespace.
	svcSwapProducerRole, svcSwapProducerNS, svcSwapProducerSA = "producer-binding", "seaweedfs", "object-bucket"
	// svcSwapNoProvider stands for a binding that holds no key provider.
	svcSwapNoProvider = "(no key provider)"
)

// svcSwapCase is what one check is about: its identifier, the Organization,
// the consumer Application, its Blueprint and alias, the capability, the
// shared implementation and the instance the alias reuses.
type svcSwapCase struct {
	id, org, app, consumer, alias, capability string
	shared, instance                          string
}

// svcSwapG02 is object storage on the shared bp-object-bucket.
var svcSwapG02 = svcSwapCase{id: svcSwapID, org: svcSwapOrg, app: svcSwapApp, consumer: svcSwapConsumer, alias: svcSwapAlias,
	capability: "object-storage", shared: svcSwapShared, instance: svcSwapShared}

// backing is the backing element that binds the alias to the shared instance.
func (s svcSwapCase) backing() []map[string]any {
	return []map[string]any{{"capability": s.capability, "alias": s.alias, "implementation": s.shared, "mode": "reuse", "instance": s.instance}}
}

// section is the name of the shared implementation's document.
func (s svcSwapCase) section() string { return s.instance + "-organization-contexts" }

// record is the consumer's file in the Organization's repository.
func (s svcSwapCase) record() string { return "intent/applications/" + s.app + ".yaml" }

// path matches the consumer's binding path, at any epoch.
func (s svcSwapCase) path() *regexp.Regexp {
	return regexp.MustCompile(`^mounted/data/` + regexp.QuoteMeta(s.org) + `/shared/binding-` + regexp.QuoteMeta(s.alias) + `/e[1-9][0-9]*$`)
}

// svcSwapReadIn runs in catalyst-api, with its Git host and token: it reads
// the file $1 of the repository of org on main and prints the answer, then a
// line with the HTTP status.
func svcSwapReadIn(org string) string {
	return `curl -sS -w '\n%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + org + "/" + intentRepoName + `/contents/$1?ref=main"`
}

// svcSwapBaoWriteAs writes a binding at $1 with check-and-set at version 0,
// the write of every writer of a binding, with the key provider id, and
// prints one line: "refused" (the path holds a version), "written", "denied"
// or "error ...".
func svcSwapBaoWriteAs(id string) string {
	return svcSwapBaoLogin + `if out=$(bao kv put -mount=mounted -cas=0 "$1" provider=` + id + ` 2>&1); then echo written
else case "$out" in
  *"check-and-set parameter did not match the current version"*) echo refused ;;
  *"Code: 403"*) echo denied ;;
  *) echo "error $(echo "$out" | tr '\n' ' ' | cut -c1-200)" ;;
esac; fi
` + svcSwapBaoRevoke
}

// svcSwapWaits: served bounds each wait for a state the route made, proof
// the wait for the function test.
type svcSwapWaits struct{ served, proof, every time.Duration }

var svcSwapDefaultWaits = svcSwapWaits{served: 15 * time.Minute, proof: 15 * time.Minute, every: 10 * time.Second}

// svcSwapGit reads the files of the Organization's repository on main.
type svcSwapGit interface {
	read(ctx context.Context, region kube.Region, path string) (doc map[string]any, sha string, err error)
}

// svcSwapOpenBao reads and writes the bindings of the case in OpenBao.
type svcSwapOpenBao interface {
	// providers returns the key provider of the binding at each path, ""
	// when the path holds no version and svcSwapNoProvider when its binding
	// holds no key provider.
	providers(ctx context.Context, region kube.Region, paths ...string) (map[string]string, error)
	// overwrite writes a binding at path as the producer of the bindings, with
	// check-and-set at version 0, and answers "refused" or "written".
	overwrite(ctx context.Context, region kube.Region, path string) (string, error)
}

// svcSwapBinding is one binding of the catalogue's read route.
type svcSwapBinding struct {
	Application    string `json:"application"`
	Alias          string `json:"alias"`
	Implementation string `json:"implementation"`
	Path           string `json:"path"`
	SectionInPlace bool   `json:"sectionInPlace"`
}

type svcSwapCheck struct {
	kubectl   kubectlFunc
	ensure    func(ctx context.Context, cc *CheckContext, slug string) error
	install   func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any, backing []map[string]any) error
	remove    func(ctx context.Context, cc *CheckContext, slug string) error
	uninstall func(ctx context.Context, cc *CheckContext, org, name string) error
	git       svcSwapGit
	bao       svcSwapOpenBao
	catalogue func(ctx context.Context, cc *CheckContext, capability, org string) ([]svcSwapBinding, error)
	waits     svcSwapWaits
	cs        svcSwapCase
}

// svcSwapFor is the check of cs on the cluster, with the waits.
func svcSwapFor(cs svcSwapCase, waits svcSwapWaits) svcSwapCheck {
	return svcSwapCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization, install: InstallBlueprintBacked, remove: RemoveOrganization, uninstall: svcSwapUninstall,
		git: svcSwapGitHost{kubectl: kube.Region.Run, cs: cs}, bao: svcSwapBao{kubectl: kube.Region.Run, cs: cs},
		catalogue: svcSwapCatalogue, waits: waits, cs: cs}
}

func init() {
	RegisterCheck(svcSwapFor(svcSwapG02, svcSwapDefaultWaits))
}

func (c svcSwapCheck) ID() string { return c.cs.id }

// svcSwapCatalogue reads the bindings of capability for the Organization
// through the catalogue's read route.
func svcSwapCatalogue(ctx context.Context, cc *CheckContext, capability, org string) ([]svcSwapBinding, error) {
	if cc.API == nil {
		return nil, errors.New("the run has no console session for the catalogue's read route")
	}
	var item struct {
		Bindings []svcSwapBinding `json:"bindings"`
	}
	if _, err := cc.API.Get(ctx, "/api/v1/catalog/capabilities/"+url.PathEscape(capability)+"?organization="+url.QueryEscape(org), &item); err != nil {
		return nil, err
	}
	return item.Bindings, nil
}

// svcSwapState is what one step leaves the next: the consumer's binding path
// and the Context recorded with it.
type svcSwapState struct {
	path    string
	context map[string]any
}

func (c svcSwapCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	cs := c.cs
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, cs.id, n, name, fn)
	}
	tried := false
	at := &svcSwapState{}
	ok := step("an Application "+cs.app+" of "+cs.consumer+" in the Organization's namespace "+cs.org+" whose alias "+cs.alias+" reuses the shared "+cs.instance+" is Ready", func(ev Evidence) error {
		tried = true
		if err := c.ensure(ctx, cc, cs.org); err != nil {
			return err
		}
		ev["organization"], ev["application"], ev["blueprint"], ev["backing"] = cs.org, cs.app, cs.consumer, cs.backing()
		if err := c.install(ctx, cc, cs.org, cs.consumer, cs.app, nil, cs.backing()); err != nil {
			return fmt.Errorf("%w; the way of its binding: %s", err, c.stands(ctx, cc.Regions, ev))
		}
		return nil
	})
	ok = ok && step("the Organization's repository records the binding of "+cs.app+" to "+cs.shared+" with the Context it serves", func(ev Evidence) error {
		return c.recorded(ctx, region, ev, at)
	})
	ok = ok && step("the section of "+cs.org+" in "+cs.section()+" of every region holds that Context, once", func(ev Evidence) error {
		return c.sections(ctx, cc.Regions, ev, at)
	})
	ok = ok && step(cs.shared+" wrote the binding, a second write there is refused, the function test of "+cs.app+" passes, with no dependsOn and no Application of "+cs.shared, func(ev Evidence) error {
		return c.served(ctx, region, ev, at)
	})
	ok = ok && step("the catalogue's read route shows the binding of "+cs.app+" with sectionInPlace true", func(ev Evidence) error {
		return c.listed(ctx, cc, ev, at)
	})
	if ok {
		step("the consumer "+cs.app+" is deleted and no region's section of "+cs.org+" in "+cs.section()+" holds its Context", func(ev Evidence) error {
			ev["application"] = cs.app
			if err := c.uninstall(ctx, cc, cs.org, cs.app); err != nil {
				return err
			}
			return c.cleared(ctx, cc.Regions, ev, cs.app)
		})
	}
	if tried {
		step("the Organization "+cs.org+" is removed and no region's "+cs.section()+" holds a section of it", func(ev Evidence) error {
			ev["organization"] = cs.org
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
			defer cancel()
			if err := c.remove(cleanup, cc, cs.org); err != nil {
				return err
			}
			return c.cleared(cleanup, cc.Regions, ev, "")
		})
	}
	return nil
}

// stands says how far the binding of a consumer that is not Ready has come, in
// each region: whether the shared implementation's document holds the
// consumer's Context (the route's commit has reached the region) and what the
// shared release reports (it has rendered the document's latest state). It only
// explains a failure and never changes a result.
func (c svcSwapCheck) stands(ctx context.Context, regions []kube.Region, ev Evidence) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	said := []string{}
	for _, region := range regions {
		doc := "its Context is in " + c.cs.section()
		if out, err := c.kubectl(region, ctx, nil, "-n", svcSwapSectionNS, "get", "configmap", c.cs.section(), "-o", "json"); err != nil {
			doc = c.cs.section() + " is not read: " + err.Error()
		} else if held, err := svcSwapLeft(c.cs, out, c.cs.app); err != nil {
			doc = err.Error()
		} else if held == "" {
			doc = "its Context is not in " + c.cs.section()
		}
		release := "the release " + c.cs.instance + " is not read"
		if out, err := c.kubectl(region, ctx, nil, "-n", svcSwapSectionNS, "get", svcSwapReleases, c.cs.instance, "-o", "json"); err != nil {
			release += ": " + err.Error()
		} else if hr := (kube.Object{}); json.Unmarshal(out, &hr) == nil {
			status, reason, _, _ := hr.Condition("Ready")
			release = "the release " + c.cs.instance + " is Ready=" + nonEmpty(status, "none") + " " + reason
			if history := hr.Objects("status", "history"); len(history) > 0 {
				release += fmt.Sprintf(", revision %d deployed %s", history[0].Int("version"), history[0].Str("lastDeployed"))
			}
		}
		said = append(said, "region "+region.ID+": "+doc+", "+release)
	}
	ev["binding_way"] = said
	return strings.Join(said, "; ")
}

// recorded reads the consumer's file of the Organization's repository and
// wants its binding of the alias on the shared implementation, with the
// Context the implementation serves.
func (c svcSwapCheck) recorded(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState) error {
	cs := c.cs
	_, err := poll(ctx, c.waits.served, c.waits.every, func() (bool, string, error) {
		doc, _, err := c.git.read(ctx, region, cs.record())
		if err != nil {
			return false, err.Error(), nil
		}
		b, _ := kube.Object(doc).Get("spec", "parameters", "bindings", cs.alias).(map[string]any)
		ev["binding"] = b
		if b == nil {
			return false, "", fmt.Errorf("%s of %s/%s binds no alias %s", cs.record(), cs.org, intentRepoName, cs.alias)
		}
		bo := kube.Object(b)
		path := bo.Str("path")
		if bo.Str("capability") != cs.capability || bo.Str("contract") != "v1" || bo.Str("mountPath") != "/bindings/"+cs.alias ||
			bo.Str("implementation") != cs.shared || !cs.path().MatchString(path) {
			return false, "", fmt.Errorf("the binding %s of %s is capability %q, contract %q, mountPath %q, implementation %q, path %q; want %s, v1, /bindings/%s, %s and a path matching %s",
				cs.alias, cs.app, bo.Str("capability"), bo.Str("contract"), bo.Str("mountPath"), bo.Str("implementation"), path, cs.capability, cs.alias, cs.shared, cs.path())
		}
		served, _ := bo.Get("context").(map[string]any)
		co := kube.Object(served)
		if served == nil || co.Str("name") != cs.app || co.Str("alias") != cs.alias || co.Str("capability") != cs.capability ||
			co.Str("consumer", "blueprint") != cs.consumer || co.Str("consumer", "application") != cs.app ||
			co.Str("consumer", "namespace") != cs.org || co.Str("consumer", "mode") != "shared" || co.Str("binding", "path") != path {
			return false, "", fmt.Errorf("the Context recorded for %s is %v; want name %s, alias %s, %s, a shared consumer %s of %s in namespace %s and the binding path %s",
				cs.app, served, cs.app, cs.alias, cs.capability, cs.app, cs.consumer, cs.org, path)
		}
		at.path, at.context = path, served
		// The Context in the document also names the identity of the
		// Organization, which the file carries as an annotation.
		if id := kube.Object(doc).Str("metadata", "annotations", svcSwapOrgID); id != "" {
			consumer, _ := co.Get("consumer").(map[string]any)
			consumer["organizationId"] = id
		}
		return true, "", nil
	})
	return err
}

// sections wants, in every region, the Organization's section of the shared
// implementation's document to hold the recorded Context once.
func (c svcSwapCheck) sections(ctx context.Context, regions []kube.Region, ev Evidence, at *svcSwapState) error {
	found := map[string]string{}
	ev["sections"] = found
	for _, region := range regions {
		_, err := poll(ctx, c.waits.served, c.waits.every, func() (bool, string, error) {
			out, err := c.kubectl(region, ctx, nil, "-n", svcSwapSectionNS, "get", "configmap", c.cs.section(), "-o", "json")
			if err != nil {
				return false, fmt.Sprintf("region %s: the ConfigMap %s/%s: %v", region.ID, svcSwapSectionNS, c.cs.section(), err), nil
			}
			pending, err := svcSwapSection(c.cs, out, at.context)
			if err != nil || pending != "" {
				return false, "region " + region.ID + ": " + pending, err
			}
			found[region.ID] = "in place"
			return true, "", nil
		})
		if err != nil {
			return fmt.Errorf("region %s: %w", region.ID, err)
		}
	}
	return nil
}

// svcSwapSection says why the ConfigMap out does not hold the Context want in
// the section of the Organization's namespace yet, or fails when it holds it
// twice.
func svcSwapSection(cs svcSwapCase, out []byte, want map[string]any) (string, error) {
	contexts, pending, err := svcSwapContexts(cs, out)
	if err != nil || pending != "" {
		return pending, err
	}
	var mine []map[string]any
	for _, e := range contexts[cs.org][cs.org] {
		if e["name"] == cs.app && e["alias"] == cs.alias {
			mine = append(mine, e)
		}
	}
	switch {
	case len(mine) == 0:
		return fmt.Sprintf("the section %s/%s of %s holds no Context of %s", cs.org, cs.org, cs.section(), cs.app), nil
	case len(mine) > 1:
		return "", fmt.Errorf("the section %s/%s of %s holds %d Contexts of %s; want one", cs.org, cs.org, cs.section(), len(mine), cs.app)
	case !svcSwapSame(mine[0], want):
		return fmt.Sprintf("the section %s/%s of %s holds the Context %v; the Organization's repository records %v", cs.org, cs.org, cs.section(), mine[0], want), nil
	}
	return "", nil
}

// svcSwapContexts reads the organizationContexts of the ConfigMap out, the
// document of the shared implementation, or says why it cannot yet.
func svcSwapContexts(cs svcSwapCase, out []byte) (map[string]map[string][]map[string]any, string, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &cm); err != nil {
		return nil, "", fmt.Errorf("the ConfigMap %s is not JSON: %v", cs.section(), err)
	}
	raw, ok := cm.Data["values.yaml"]
	if !ok {
		return nil, fmt.Sprintf("the ConfigMap %s has no values.yaml", cs.section()), nil
	}
	var doc struct {
		Contexts map[string]map[string][]map[string]any `json:"organizationContexts"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, "", fmt.Errorf("the values of %s are not JSON: %v", cs.section(), err)
	}
	return doc.Contexts, "", nil
}

// svcSwapLeft says what the ConfigMap out still holds of the Organization
// after a removal: with app, a Context of app in the Organization's section;
// without, the section itself, unless it is empty: that is the mark of a removed
// Organization, which holds nothing. "" is nothing.
func svcSwapLeft(cs svcSwapCase, out []byte, app string) (string, error) {
	contexts, pending, err := svcSwapContexts(cs, out)
	if err != nil || pending != "" {
		return pending, err
	}
	section := contexts[cs.org]
	if app == "" {
		if len(section) > 0 {
			return fmt.Sprintf("%s still holds a section of the Organization %s: %v", cs.section(), cs.org, section), nil
		}
		return "", nil
	}
	for ns, list := range section {
		for _, e := range list {
			if e["name"] == app {
				return fmt.Sprintf("the section %s/%s of %s still holds the Context of %s", cs.org, ns, cs.section(), app), nil
			}
		}
	}
	return "", nil
}

// cleared waits until no region's document of the shared implementation
// holds, after a removal, a Context of app (app "": a section of the
// Organization): a removal takes them out of every region. A region the API
// server answers NotFound for has no document, so nothing of the
// Organization; any other error of the read is still pending.
func (c svcSwapCheck) cleared(ctx context.Context, regions []kube.Region, ev Evidence, app string) error {
	gone := map[string]string{}
	ev["sections"] = gone
	for _, region := range regions {
		_, err := poll(ctx, c.waits.served, c.waits.every, func() (bool, string, error) {
			out, err := c.kubectl(region, ctx, nil, "-n", svcSwapSectionNS, "get", "configmap", c.cs.section(), "-o", "json")
			if err != nil && strings.Contains(err.Error(), "(NotFound)") {
				gone[region.ID] = "no document"
				return true, "", nil
			}
			if err != nil {
				return false, fmt.Sprintf("region %s: the ConfigMap %s/%s: %v", region.ID, svcSwapSectionNS, c.cs.section(), err), nil
			}
			left, err := svcSwapLeft(c.cs, out, app)
			if err != nil || left != "" {
				return false, "region " + region.ID + ": " + left, err
			}
			gone[region.ID] = "gone"
			return true, "", nil
		})
		if err != nil {
			return fmt.Errorf("region %s: %w", region.ID, err)
		}
	}
	return nil
}

// svcSwapUninstall deletes the Application name of the Organization org
// through the delete route, which removes its Context from the Organization's
// section of every shared document before its record.
func svcSwapUninstall(ctx context.Context, cc *CheckContext, org, name string) error {
	if err := fixtureRefuse(cc, org); err != nil {
		return err
	}
	if cc.Deploy == nil || cc.Deploy.ID == "" {
		return errors.New("the run names no deployment, so the Application cannot be deleted")
	}
	path := "/api/v1/sovereigns/" + url.PathEscape(cc.Deploy.ID) + "/applications/" + url.PathEscape(name) + "?namespace=" + url.QueryEscape(org)
	res, err := cc.API.Do(ctx, "DELETE", path, nil)
	if err != nil {
		return err
	}
	if res.Status < 200 || res.Status > 299 {
		return fmt.Errorf("DELETE %s: HTTP %d: %s", path, res.Status, trunc(string(res.Body), 300))
	}
	return nil
}

// svcSwapSame compares two JSON objects by their JSON values.
func svcSwapSame(a, b map[string]any) bool {
	norm := func(v map[string]any) any {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var out any
		if json.Unmarshal(raw, &out) != nil {
			return nil
		}
		return out
	}
	x, y := norm(a), norm(b)
	return x != nil && reflect.DeepEqual(x, y)
}

// served waits until the binding at the path is the one the shared
// implementation wrote, wants a second write there refused, the function test
// to pass with no dependsOn, and no Application of the implementation.
func (c svcSwapCheck) served(ctx context.Context, region kube.Region, ev Evidence, at *svcSwapState) error {
	if _, err := poll(ctx, c.waits.served, c.waits.every, func() (bool, string, error) {
		providers, err := c.bao.providers(ctx, region, at.path)
		if err != nil {
			return false, err.Error(), nil
		}
		ev["providers"] = providers
		pending, err := svcSwapProvidedBy(providers[at.path], at.path, c.cs.shared)
		return pending == "" && err == nil, pending, err
	}); err != nil {
		return err
	}
	if err := c.held(ctx, region, ev, at.path, c.cs.shared); err != nil {
		return err
	}
	if err := c.proof(ctx, region, ev); err != nil {
		return err
	}
	return c.alone(ctx, region, ev)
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
	_, err := poll(ctx, c.waits.served, c.waits.every, func() (bool, string, error) {
		answer, err := c.bao.overwrite(ctx, region, path)
		if err != nil {
			return false, "the second write on " + path + " is not measured: " + err.Error(), nil
		}
		ev["second_write"] = map[string]string{"path": path, "answer": answer}
		if answer != "refused" {
			return false, "", fmt.Errorf("a second write on %s, which holds the binding of %s, was %s; one binding path has one writer", path, impl, answer)
		}
		providers, err := c.bao.providers(ctx, region, path)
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

// proof waits until every HelmRelease of the consumer has a function test
// result and wants each to pass; a HelmRelease of the consumer with a
// dependsOn fails it: a consumer of a shared instance waits on its mount.
func (c svcSwapCheck) proof(ctx context.Context, region kube.Region, ev Evidence) error {
	results := map[string]string{}
	ev["function_tests"] = results
	_, err := poll(ctx, c.waits.proof, c.waits.every, func() (bool, string, error) {
		out, err := c.kubectl(region, ctx, nil, "-n", c.cs.org, "get", svcSwapReleases, "-l", secAppAppLabel+"="+c.cs.app, "-o", "json")
		if err != nil {
			return false, err.Error(), nil
		}
		var list struct {
			Items []kube.Object `json:"items"`
		}
		if err := json.Unmarshal(out, &list); err != nil {
			return false, "", fmt.Errorf("the HelmReleases of %s are not JSON: %v", c.cs.app, err)
		}
		if len(list.Items) == 0 {
			return false, fmt.Sprintf("no HelmRelease labelled %s=%s in namespace %s", secAppAppLabel, c.cs.app, c.cs.org), nil
		}
		pending := ""
		for _, hr := range list.Items {
			if deps := hr.Objects("spec", "dependsOn"); len(deps) > 0 {
				return false, "", fmt.Errorf("the HelmRelease %s of %s depends on %v; a consumer of a shared instance has no dependsOn", hr.Name(), c.cs.app, deps)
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
	return err
}

// alone wants the consumer the one Application of the case in the
// Organization's namespace and no Application of the shared implementation:
// the instance is the one of the kit or of the module.
func (c svcSwapCheck) alone(ctx context.Context, region kube.Region, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", c.cs.org, "get", svcSwapApps, "-o", "json")
	if err != nil {
		return fmt.Errorf("the Applications of %s: %v", c.cs.org, err)
	}
	var list struct {
		Items []kube.Object `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("the Applications of %s are not JSON: %v", c.cs.org, err)
	}
	consumer := false
	var names []string
	for _, app := range list.Items {
		names = append(names, app.Name())
		switch bp := app.Str("spec", "blueprintRef", "name"); {
		case bp == c.cs.shared:
			return fmt.Errorf("the Application %s of %s is in namespace %s; a shared implementation has no Application of its own", app.Name(), c.cs.shared, c.cs.org)
		case app.Name() == c.cs.app && bp == c.cs.consumer:
			consumer = true
		}
	}
	ev["applications"] = names
	if !consumer {
		return fmt.Errorf("no Application %s of %s in namespace %s", c.cs.app, c.cs.consumer, c.cs.org)
	}
	return nil
}

// listed waits until the catalogue's read route shows the consumer's binding
// with its section in place, by the shared implementation at the path.
func (c svcSwapCheck) listed(ctx context.Context, cc *CheckContext, ev Evidence, at *svcSwapState) error {
	cs := c.cs
	_, err := poll(ctx, c.waits.served, c.waits.every, func() (bool, string, error) {
		bindings, err := c.catalogue(ctx, cc, cs.capability, cs.org)
		if err != nil {
			return false, "the catalogue's read route: " + err.Error(), nil
		}
		ev["catalogue"] = bindings
		for _, b := range bindings {
			if b.Application != cs.app || b.Alias != cs.alias {
				continue
			}
			if b.Implementation != cs.shared || b.Path != at.path {
				return false, "", fmt.Errorf("the catalogue shows the binding %s of %s by %q at %q; want %s at %s", cs.alias, cs.app, b.Implementation, b.Path, cs.shared, at.path)
			}
			if !b.SectionInPlace {
				return false, fmt.Sprintf("the catalogue shows the binding %s of %s with sectionInPlace false", cs.alias, cs.app), nil
			}
			return true, "", nil
		}
		return false, fmt.Sprintf("the catalogue of %s shows no binding %s of %s for %s", cs.capability, cs.alias, cs.app, cs.org), nil
	})
	return err
}

// svcSwapGitHost reads through catalyst-api, with its Git host and token; a
// file read is decoded from YAML by kubectl on the client side.
type svcSwapGitHost struct {
	kubectl kubectlFunc
	cs      svcSwapCase
}

func (g svcSwapGitHost) read(ctx context.Context, region kube.Region, path string) (map[string]any, string, error) {
	out, err := g.kubectl(region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", svcSwapReadIn(g.cs.org), "sh", path)
	if err != nil {
		return nil, "", fmt.Errorf("read %s of %s/%s: %v", path, g.cs.org, intentRepoName, err)
	}
	answer, status := cldG04Status(out)
	if status != "200" {
		return nil, "", fmt.Errorf("read %s of %s/%s: HTTP %s %s", path, g.cs.org, intentRepoName, status, cldG04Short(answer))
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

// svcSwapBao calls OpenBao in a running server pod: it reads the key provider
// of bindings with a token of the Organization's default service account and
// the workload role, whose policy reads mounted/data/<org>/shared/*, and
// writes a binding with a token of the producer's service account and the
// producer role, whose policy creates below mounted/data/+/shared/binding-*
// and reads no value.
type svcSwapBao struct {
	kubectl kubectlFunc
	cs      svcSwapCase
}

func (b svcSwapBao) providers(ctx context.Context, region kube.Region, paths ...string) (map[string]string, error) {
	lines, err := b.run(ctx, region, b.cs.org, "default", "workload", svcSwapBaoRead, paths...)
	if err != nil {
		return nil, err
	}
	return svcSwapProviders(b.cs.org, lines, paths)
}

func (b svcSwapBao) overwrite(ctx context.Context, region kube.Region, path string) (string, error) {
	lines, err := b.run(ctx, region, svcSwapProducerNS, svcSwapProducerSA, svcSwapProducerRole, svcSwapBaoWriteAs(b.cs.id), path)
	return svcSwapWritten(lines, err, path)
}

// run logs in through role with a token of the service account ns/sa, runs
// script on args, one line of answer per arg (svcSwapBaoWriteAs: one in all), and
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
	out, err = b.kubectl(region, ctx, strings.NewReader(secBaoEnv+head+"\n"+script), "-n", secScopeBaoNS, "exec", "-i", pods[0], "-c", secScopeBaoTarget, "--", "sh", "-s")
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

// svcSwapProviders parses the lines of svcSwapBaoRead, one per path, read
// with the workload role of org.
func svcSwapProviders(org string, lines, paths []string) (map[string]string, error) {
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
			return nil, fmt.Errorf("the workload role of %s may not read %s", org, p)
		default:
			return nil, fmt.Errorf("the key provider of %s: %s", p, line)
		}
	}
	return providers, nil
}

// svcSwapWritten parses the answer of svcSwapBaoWriteAs on path: "refused" or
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
