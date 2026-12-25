package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// MIG-G09: a source provider, a storage map, a network map, a plan and a
// Migration created through the migration routes of the console API are
// files in the fleet repository, Flux applies them and they become Ready; the
// route refuses a plan of an unknown flavor; and a cutover time set through
// the route reaches the Migration in the cluster.
const migrationIntentID = "MIG-G09"

const (
	// migIntentRoutes is the prefix of the migration routes.
	migIntentRoutes = "/api/v1/migration/"
	// migIntentNoFlavor is a flavor no cloud profile holds.
	migIntentNoFlavor = "gate.no-such-flavor.1"
	// migIntentWait is the most Flux takes to apply a commit of the fleet
	// repository: one interval of Kustomization sovereign-intent (10m,
	// clusters/_template/sovereign-region/base/intent-kustomization.yaml)
	// and a margin.
	migIntentWait = 12 * time.Minute
	// migIntentCancelWait is the most a canceled Migration takes to stop.
	migIntentCancelWait = 5 * time.Minute
	// migIntentCutover is how far ahead the cutover times of the check lie,
	// so no machine of the run ever reaches its cutover.
	migIntentCutover = 30 * 24 * time.Hour
)

// migIntentContents runs in catalyst-api with its Git host and token and
// prints the contents record of file $1 of branch main of the fleet
// repository (it carries the blob sha), a line break and the HTTP status.
const migIntentContents = `curl -sS -w '\n%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents/$1?ref=main"`

// migIntentDeleteFile runs in catalyst-api and removes file $1 of the fleet
// repository with the request $2 ({sha, message, branch}); it prints the
// answer, a line break and the HTTP status.
const migIntentDeleteFile = `curl -sS -w '\n%{http_code}' -X DELETE -H "Authorization: token $CATALYST_GITEA_TOKEN" -H "Content-Type: application/json" --data "$2" "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents/$1"`

// migIntentKind is one migration kind: its segment of the routes ("" when no
// route writes it by name), its folder in the intent and its resource.
type migIntentKind struct{ route, plural, resource string }

var (
	migIntentProvider = migIntentKind{"source-providers", "sourceproviders", resProvider}
	migIntentStorage  = migIntentKind{"storage-maps", "storagemaps", resStorageMap}
	migIntentNetwork  = migIntentKind{"network-maps", "networkmaps", resNetworkMap}
	migIntentPlan     = migIntentKind{"plans", "migrationplans", resPlan}
	migIntentRun      = migIntentKind{"", "migrations", resMigration}
)

// kind is the Kind of the objects of k.
func (k migIntentKind) kind() string { return kindOf(strings.SplitN(k.resource, ".", 2)[0]) }

type migrationIntentCheck struct{ env migrationEnv }

func init() { RegisterCheck(migrationIntentCheck{env: migrationLive()}) }

func (migrationIntentCheck) ID() string { return migrationIntentID }

// migIntentObject is one object the run wrote, with the change of its last
// write.
type migIntentObject struct {
	k      migIntentKind
	name   string
	change string
}

// migIntent is one run of the check: what it wrote and the changes it saw.
type migIntent struct {
	e       migrationEnv
	api     *api.Client
	r       kube.Region
	fqdn    string
	changes []string
	written []*migIntentObject
}

func (c migrationIntentCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	e := c.env
	fqdn := sovereignFQDN(cc.Prior)
	var missing error
	switch {
	case cc.API == nil || cc.API.Base == "":
		missing = errors.New("the check needs the console API: its routes write the intent")
	case len(cc.Regions) == 0:
		missing = errors.New("the check needs one region")
	case fqdn == "":
		missing = errors.New("the check needs the Sovereign's FQDN from step D0.1: it names the intent folder")
	}
	if missing != nil {
		checkStep(rec, migrationIntentID, 1, "the vm-migration release is Ready", func(Evidence) error { return missing })
		return nil
	}
	f := &migrationFixture{region: cc.Regions[0]}
	if !checkStep(rec, migrationIntentID, 1, "the vm-migration release is Ready, its function test passed, and one node is in the migration pool", func(ev Evidence) error {
		return e.release(ctx, cc, f, ev, migrationIntentID)
	}) {
		return nil
	}
	m := &migIntent{e: e, api: cc.API, r: f.region, fqdn: fqdn}
	AtEnd(migrationIntentID, m.end)
	base := e.migrationName("mig-g09")
	provider := m.object(migIntentProvider, base+"-source")
	storage := m.object(migIntentStorage, base+"-storage")
	network := m.object(migIntentNetwork, base+"-network")
	plan := m.object(migIntentPlan, base+"-plan")
	run := m.object(migIntentRun, base+"-run")
	planSpec := func(flavor string) map[string]any {
		return map[string]any{"provider": provider.name, "type": "cold",
			"target": map[string]any{"route": "cloud-server", "region": f.writerRegion, "organization": "acceptance"},
			"map":    map[string]any{"network": network.name, "storage": storage.name},
			"vms": []any{map[string]any{"id": migrationVM, "name": migrationVM, "flavor": flavor,
				"disks": []any{map[string]any{"url": migrationDiskURL, "sha256": migrationDiskSHA256}}}}}
	}
	if !checkStep(rec, migrationIntentID, 2, "the routes commit a SourceProvider, a StorageMap and a NetworkMap, each as a change of its own", func(ev Evidence) error {
		class, err := e.defaultStorageClass(ctx, m.r)
		if err != nil {
			return err
		}
		cidr, err := e.nodeCIDR(ctx, m.r)
		if err != nil {
			return err
		}
		ev["storage_class"], ev["cidr"] = class, cidr
		source := map[string]any{"id": migrationSourceID, "name": migrationSourceID}
		for _, w := range []struct {
			o    *migIntentObject
			spec map[string]any
		}{
			{provider, map[string]any{"type": "image"}},
			{storage, map[string]any{"provider": provider.name, "map": []any{map[string]any{"source": source,
				"destination": map[string]any{"storageClass": class}}}}},
			{network, map[string]any{"provider": provider.name, "map": []any{map[string]any{"source": source,
				"destination": map[string]any{"type": "subnet", "subnetId": "local", "cidr": cidr}}}}},
		} {
			if err := m.put(ctx, w.o, w.spec, ev); err != nil {
				return err
			}
		}
		return nil
	}) {
		return nil
	}
	var flavor string
	if !checkStep(rec, migrationIntentID, 3, "the route refuses a plan of an unknown flavor and names the flavors it knows; it commits the plan of a known one", func(ev Evidence) error {
		res, err := m.send(ctx, plan, http.MethodPut, migIntentRoutes+plan.k.route+"/"+plan.name, planSpec(migIntentNoFlavor))
		if err != nil {
			return err
		}
		ev["unknown_status"] = res.Status
		var refusal struct {
			Error   string   `json:"error"`
			Unknown []string `json:"unknown"`
			Flavors []string `json:"flavors"`
		}
		if res.Status != http.StatusUnprocessableEntity {
			return fmt.Errorf("a plan of flavor %s: HTTP %d, want 422 flavor-unknown: %s", migIntentNoFlavor, res.Status, api.Snippet(res.Body))
		}
		if err := res.JSON(&refusal); err != nil {
			return fmt.Errorf("the refusal of flavor %s: %w", migIntentNoFlavor, err)
		}
		ev["flavors"] = refusal.Flavors
		switch {
		case refusal.Error != "flavor-unknown" || !slices.Contains(refusal.Unknown, migIntentNoFlavor):
			return fmt.Errorf("a plan of flavor %s is refused as %q of %v; want flavor-unknown of it", migIntentNoFlavor, refusal.Error, refusal.Unknown)
		case len(refusal.Flavors) == 0:
			return errors.New("the refusal names no flavor the Sovereign knows")
		case slices.Contains(refusal.Flavors, migIntentNoFlavor):
			return fmt.Errorf("the refusal lists flavor %s as known", migIntentNoFlavor)
		}
		flavor = refusal.Flavors[0]
		ev["flavor"] = flavor
		return m.put(ctx, plan, planSpec(flavor), ev)
	}) {
		return nil
	}
	if !checkStep(rec, migrationIntentID, 4, "each of the four is a file in Git of its change, Flux applies it and it is Ready", func(ev Evidence) error {
		for _, o := range []*migIntentObject{provider, storage, network, plan} {
			file, err := m.file(ctx, o)
			if err != nil {
				return err
			}
			if o == plan {
				vms := file.Objects("spec", "vms")
				if len(vms) != 1 || vms[0].Str("flavor") != flavor {
					return fmt.Errorf("the plan in Git does not hold one machine of flavor %s", flavor)
				}
			}
		}
		for _, o := range []*migIntentObject{provider, storage, network, plan} {
			if _, err := m.applied(ctx, o); err != nil {
				return err
			}
			if err := e.waitFor(ctx, migrationReadyWait, o.k.kind()+" "+o.name+" Ready", func() (bool, string, error) {
				live, ok, err := e.get(ctx, m.r, migrationNS, o.k.resource, o.name)
				if err != nil || !ok {
					return false, "absent", err
				}
				ready, state := condition(live, "Ready")
				return ready, state, nil
			}); err != nil {
				return err
			}
		}
		ev["applied"] = len(m.changes)
		return nil
	}) {
		return nil
	}
	at := e.now().UTC().Add(migIntentCutover).Truncate(time.Second)
	if !checkStep(rec, migrationIntentID, 5, "the route starts a Migration of the plan with a cutover time; the file in Git holds both and Flux applies it", func(ev Evidence) error {
		res, err := m.send(ctx, run, http.MethodPost, migIntentRoutes+plan.k.route+"/"+plan.name+"/migrations",
			map[string]any{"name": run.name, "vms": []string{migrationVM}, "cutover": at.Format(time.RFC3339)})
		if err != nil {
			return err
		}
		if err := m.accepted(run, res, ev); err != nil {
			return err
		}
		file, err := m.file(ctx, run)
		if err != nil {
			return err
		}
		if got := file.Str("spec", "plan"); got != plan.name {
			return fmt.Errorf("the Migration in Git runs plan %q; want %s", got, plan.name)
		}
		if err := cutoverAt(file, at); err != nil {
			return fmt.Errorf("the Migration in Git: %w", err)
		}
		_, err = m.applied(ctx, run)
		return err
	}) {
		return nil
	}
	at = at.Add(24 * time.Hour)
	if !checkStep(rec, migrationIntentID, 6, "a cutover time set through the route reaches the Migration in the cluster", func(ev Evidence) error {
		ev["cutover"] = at.Format(time.RFC3339)
		res, err := m.send(ctx, run, http.MethodPost, migIntentRoutes+"migrations/"+run.name+"/cutover", map[string]any{"at": at.Format(time.RFC3339)})
		if err != nil {
			return err
		}
		if err := m.accepted(run, res, ev); err != nil {
			return err
		}
		file, err := m.file(ctx, run)
		if err != nil {
			return err
		}
		if err := cutoverAt(file, at); err != nil {
			return fmt.Errorf("the Migration in Git: %w", err)
		}
		live, err := m.applied(ctx, run)
		if err != nil {
			return err
		}
		if err := cutoverAt(live, at); err != nil {
			return fmt.Errorf("the Migration in the cluster: %w", err)
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, migrationIntentID, 7, "the Migration canceled through the route is Canceled and Ready", func(ev Evidence) error {
		res, err := m.send(ctx, run, http.MethodPost, migIntentRoutes+"migrations/"+run.name+"/cancel", map[string]any{"vms": []string{migrationVM}})
		if err != nil {
			return err
		}
		if err := m.accepted(run, res, ev); err != nil {
			return err
		}
		if _, err := m.applied(ctx, run); err != nil {
			return err
		}
		return e.waitFor(ctx, migIntentCancelWait, "Migration "+run.name+" Canceled and Ready", func() (bool, string, error) {
			live, ok, err := e.get(ctx, m.r, migrationNS, resMigration, run.name)
			if err != nil || !ok {
				return false, "absent", err
			}
			phase, state := migrationPhase(live)
			ready, readiness := condition(live, "Ready")
			state += "; " + readiness
			ev["state"] = state
			if phase != "Canceled" && migrationEnded(phase) {
				return false, state, errors.New(state)
			}
			return phase == "Canceled" && ready, state, nil
		})
	})
	return nil
}

// object names one object of the run.
func (m *migIntent) object(k migIntentKind, name string) *migIntentObject {
	return &migIntentObject{k: k, name: name}
}

// send calls the console API for o, which is from then on removed at the
// end: a write whose answer is lost may still be committed.
func (m *migIntent) send(ctx context.Context, o *migIntentObject, method, path string, body any) (*api.Response, error) {
	if !slices.Contains(m.written, o) {
		m.written = append(m.written, o)
	}
	res, err := m.api.Do(ctx, method, path, body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	return res, nil
}

// put writes spec as o through its route and wants the change accepted.
func (m *migIntent) put(ctx context.Context, o *migIntentObject, spec map[string]any, ev Evidence) error {
	res, err := m.send(ctx, o, http.MethodPut, migIntentRoutes+o.k.route+"/"+o.name, spec)
	if err != nil {
		return err
	}
	return m.accepted(o, res, ev)
}

// accepted wants res to be 202 with a change in the header and the body that
// is new to the run, and records it as the change of o.
func (m *migIntent) accepted(o *migIntentObject, res *api.Response, ev Evidence) error {
	what := o.k.kind() + " " + o.name
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("%s: HTTP %d, want 202: %s", what, res.Status, api.Snippet(res.Body))
	}
	var body struct {
		ChangeID string `json:"changeId"`
	}
	if err := res.JSON(&body); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	change := res.Header.Get("Catalyst-Change-Id")
	switch {
	case change == "":
		return fmt.Errorf("%s: the answer carries no Catalyst-Change-Id", what)
	case body.ChangeID != change:
		return fmt.Errorf("%s: the body names change %q, the header %q", what, body.ChangeID, change)
	case slices.Contains(m.changes, change):
		return fmt.Errorf("%s: change %s is the one of an earlier write", what, change)
	}
	m.changes = append(m.changes, change)
	o.change = change
	ev["changes"] = slices.Clone(m.changes)
	return nil
}

// path is the file of o in the fleet repository.
func (m *migIntent) path(o *migIntentObject) string {
	return "clusters/" + m.fqdn + "/intent/migration/" + o.k.plural + "/" + o.name + ".yaml"
}

// git runs script in catalyst-api with args and splits what it prints into
// the answer and the HTTP status.
func (m *migIntent) git(ctx context.Context, script string, args ...string) (string, int, error) {
	out, err := m.e.run(ctx, m.r, "", offerServedNS, append([]string{"exec", "deploy/catalyst-api", "--", "sh", "-c", script, "sh"}, args...)...)
	if err != nil {
		return "", 0, fmt.Errorf("the fleet repository through catalyst-api: %w", err)
	}
	text := strings.TrimRight(string(out), "\n")
	cut := strings.LastIndex(text, "\n")
	status, err := strconv.Atoi(strings.TrimSpace(text[cut+1:]))
	if err != nil {
		return "", 0, fmt.Errorf("the fleet repository printed no HTTP status: %q", trunc(text, 200))
	}
	return text[:max(cut, 0)], status, nil
}

// file reads o from the fleet repository, decodes it and wants it to be o in
// vm-migration-system, written by the last change of o.
func (m *migIntent) file(ctx context.Context, o *migIntentObject) (kube.Object, error) {
	path := m.path(o)
	text, status, err := m.git(ctx, offerServedRead, path)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("the fleet repository answers HTTP %d for %s; want 200", status, path)
	}
	out, err := m.e.run(ctx, m.r, text, "", "create", "--dry-run=client", "-o", "json", "-f", "-")
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	var file kube.Object
	if err := json.Unmarshal(out, &file); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	got := []string{file.Str("kind"), file.Namespace(), file.Name(), file.Str("metadata", "annotations", intentChangeAnnotation)}
	if want := []string{o.k.kind(), migrationNS, o.name, o.change}; !slices.Equal(got, want) {
		return nil, fmt.Errorf("%s holds %s %s/%s of change %q; want %s %s/%s of change %s", path, got[0], got[1], got[2], got[3], want[0], want[1], want[2], want[3])
	}
	return file, nil
}

// applied waits until the cluster holds o as its last change wrote it.
func (m *migIntent) applied(ctx context.Context, o *migIntentObject) (kube.Object, error) {
	var live kube.Object
	err := m.e.waitFor(ctx, migIntentWait, o.k.kind()+" "+o.name+" of change "+o.change+" applied", func() (bool, string, error) {
		got, ok, err := m.e.get(ctx, m.r, migrationNS, o.k.resource, o.name)
		if err != nil || !ok {
			return false, "absent", err
		}
		live = got
		change := got.Str("metadata", "annotations", intentChangeAnnotation)
		return change == o.change, "the cluster holds change " + nonEmpty(change, "none"), nil
	})
	return live, err
}

// cutoverAt wants the cutover time of Migration o to be at.
func cutoverAt(o kube.Object, at time.Time) error {
	s := o.Str("spec", "cutover")
	if t, err := time.Parse(time.RFC3339, s); err != nil || !t.Equal(at) {
		return fmt.Errorf("spec.cutover is %q; want %s", s, at.Format(time.RFC3339))
	}
	return nil
}

// end removes from Git what the run wrote, newest first, and waits until the
// cluster holds none of it.
func (m *migIntent) end(ctx context.Context, rec StepRecorder) {
	for i := len(m.written) - 1; i >= 0; i-- {
		o := m.written[i]
		rec.Step(migrationIntentID+".end-"+o.name, o.k.kind()+" "+o.name+" this run wrote is removed from Git", func(ev Evidence) error {
			if o.k.route == "" {
				return m.unfile(ctx, o, ev)
			}
			res, err := m.api.Do(ctx, http.MethodDelete, migIntentRoutes+o.k.route+"/"+o.name, nil)
			if err != nil {
				return err
			}
			ev["status"] = res.Status
			if res.Status != http.StatusAccepted && res.Status != http.StatusNotFound {
				return fmt.Errorf("DELETE %s %s: HTTP %d, want 202 or 404: %s", o.k.route, o.name, res.Status, api.Snippet(res.Body))
			}
			return nil
		})
	}
	if len(m.written) == 0 {
		return
	}
	rec.Step(migrationIntentID+".end-gone", "the cluster holds nothing this run wrote", func(Evidence) error {
		return m.e.waitFor(ctx, migIntentWait, "the objects of this run pruned", func() (bool, string, error) {
			for _, o := range m.written {
				_, ok, err := m.e.get(ctx, m.r, migrationNS, o.k.resource, o.name)
				if err != nil || ok {
					return false, o.k.kind() + " " + o.name + " is still there", err
				}
			}
			return true, "", nil
		})
	})
}

// unfile removes the file of o from the fleet repository through Gitea: no
// route removes a Migration.
func (m *migIntent) unfile(ctx context.Context, o *migIntentObject, ev Evidence) error {
	path := m.path(o)
	text, status, err := m.git(ctx, migIntentContents, path)
	if err != nil {
		return err
	}
	ev["read_status"] = status
	switch status {
	case http.StatusNotFound:
		return nil
	case http.StatusOK:
	default:
		return fmt.Errorf("the fleet repository answers HTTP %d for %s; want 200 or 404", status, path)
	}
	var record struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal([]byte(text), &record); err != nil || record.SHA == "" {
		return fmt.Errorf("the record of %s carries no blob sha: %s", path, trunc(text, 200))
	}
	req, _ := json.Marshal(map[string]string{"sha": record.SHA, "branch": "main", "message": "test: remove " + o.k.kind() + " " + o.name + " of check " + migrationIntentID})
	text, status, err = m.git(ctx, migIntentDeleteFile, path, string(req))
	if err != nil {
		return err
	}
	ev["delete_status"] = status
	if status != http.StatusOK && status != http.StatusNotFound {
		return fmt.Errorf("removing %s: HTTP %d, want 200: %s", path, status, trunc(text, 200))
	}
	return nil
}
