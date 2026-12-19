package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check MIG-G09, intent round trip: the migration objects a sovereign-admin
// writes through the console's routes are files in Git that Flux applies.
//
//  1. The check ensures the test Organization gate-mig-g09 and writes a
//     source provider, a network map and a storage map through PUT
//     /api/v1/migration/{kind}/{name}: HTTP 202 with a Catalyst-Change-Id.
//  2. It writes a plan naming a flavor no Sovereign has: HTTP 422 with the
//     error flavor-unknown and the flavors the Sovereign knows.
//  3. It writes the plan again with the first flavor of that list: HTTP 202.
//  4. The provider, the maps and the plan are each a file
//     clusters/<fqdn>/intent/migration/<kind>/<name>.yaml of the fleet
//     repository that carries the change of its write, and the live object
//     carries the same change and is Ready.
//  5. It creates a migration of the plan through POST
//     /api/v1/migration/plans/{plan}/migrations; its file and its live object
//     carry the change of the create, and the live object is Ready.
//  6. It sets the cutover, 30 days ahead so that it never starts, through
//     POST /api/v1/migration/migrations/{name}/cutover: a new change, a file
//     and a live object that hold that time.
//
// Whatever a step gave, what the check wrote is deleted through the routes
// at the end, the migration first.
//
// The controller describes only the machines of a vSphere source, and a
// map or plan of any other source never becomes Ready, so the check reads
// the source it migrates from the environment variable MIGRATION_SOURCE: the
// JSON object migrationSource, which the run's source fixture provides.
const migrationIntentID = "MIG-G09"

const (
	migrationNS         = "vm-migration-system"            // the namespace of the migration objects and of the controller
	migrationOrg        = "gate-mig-g09"                   // the test Organization the plan lands in
	migrationSourceEnv  = "MIGRATION_SOURCE"               // the variable holding the source of the check
	migrationNoFlavor   = "gate.no-such-flavor.1"          // a flavor no Sovereign has
	migrationGroup      = ".migration.openova.io"          // the API group of the migration resources
	migrationCutover    = 30 * 24 * time.Hour              // how far ahead the cutover is set: it never starts during a run
	migrationController = "deploy/vm-migration-controller" // its WRITER_REGION is the only region a plan may target
)

// migrationSource is the vSphere source the check migrates from, given as
// JSON in MIGRATION_SOURCE. Every field is required.
type migrationSource struct {
	URL         string `json:"url"`
	Thumbprint  string `json:"thumbprint"`
	Credentials struct {
		Name  string `json:"name"`
		Epoch int64  `json:"epoch"`
	} `json:"credentials"`
	DiskLibrary  string       `json:"diskLibrary"` // the image of the disk library the copy reads vSphere disks with
	NetworkCIDRs []string     `json:"networkCIDRs"`
	Network      migrationRef `json:"network"`   // a source network of the machine
	Datastore    migrationRef `json:"datastore"` // a source datastore of the machine
	Machine      migrationRef `json:"machine"`   // the machine the plan migrates
	Subnet       struct {
		ID   string `json:"id"`
		CIDR string `json:"cidr"`
	} `json:"subnet"` // the target subnet the network maps to
	StorageClass string `json:"storageClass"` // the target storage class the datastore maps to
}

type migrationRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// readMigrationSource decodes the source and names every field it lacks.
func readMigrationSource(raw string) (migrationSource, error) {
	var s migrationSource
	if strings.TrimSpace(raw) == "" {
		return s, fmt.Errorf("%s is not set: the check needs a vSphere source, because the controller describes no machine of another source", migrationSourceEnv)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("%s is not a source: %w", migrationSourceEnv, err)
	}
	var missing []string
	for _, f := range []struct {
		name string
		ok   bool
	}{
		{"url", strings.HasPrefix(s.URL, "https://")},
		{"thumbprint", s.Thumbprint != ""},
		{"credentials.name", intentName.MatchString(s.Credentials.Name)},
		{"credentials.epoch", s.Credentials.Epoch >= 1},
		{"diskLibrary", strings.Contains(s.DiskLibrary, "@sha256:")},
		{"networkCIDRs", len(s.NetworkCIDRs) > 0},
		{"network.id", s.Network.ID != ""},
		{"datastore.id", s.Datastore.ID != ""},
		{"machine.id", s.Machine.ID != ""},
		{"subnet.id", s.Subnet.ID != ""},
		{"subnet.cidr", s.Subnet.CIDR != ""},
		{"storageClass", s.StorageClass != ""},
	} {
		if !f.ok {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return s, fmt.Errorf("%s lacks or holds no valid %s", migrationSourceEnv, strings.Join(missing, ", "))
	}
	return s, nil
}

type migrationIntentCheck struct {
	kubectl           kubectlFunc
	env               func(string) string
	now               func() time.Time
	wait, gone, every time.Duration // the wait for Flux and the controller, the wait of each delete, the interval
}

func init() {
	RegisterCheck(migrationIntentCheck{kubectl: kube.Region.Run, env: os.Getenv, now: time.Now,
		wait: 20 * time.Minute, gone: 3 * time.Minute, every: 10 * time.Second})
}

func (migrationIntentCheck) ID() string { return migrationIntentID }

// migrationObject is one object the check writes.
type migrationObject struct {
	kind     string // the kind of the route and the folder of its file
	typ      string // the kind of the object
	resource string // the resource kubectl reads
	name     string
	change   string // the Catalyst-Change-Id of its last write
	written  bool   // a write answered 2xx: the cleanup deletes it
}

func (o *migrationObject) path() string {
	return "/api/v1/migration/" + o.kind + "/" + url.PathEscape(o.name)
}

// migrationFile decodes a file of Git and a live object alike.
type migrationFile struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Plan    string `json:"plan"`
		Cutover string `json:"cutover"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

func (f migrationFile) change() string { return f.Metadata.Annotations[intentChangeAnnotation] }

func (f migrationFile) ready() (bool, string) {
	for _, c := range f.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True", "Ready " + c.Status + " " + c.Reason + ": " + c.Message
		}
	}
	return false, "no Ready condition"
}

type migrationRun struct {
	c                             migrationIntentCheck
	cc                            *CheckContext
	region                        kube.Region
	src                           migrationSource
	writer, flavor                string
	at                            time.Time
	provider, network, disk, plan *migrationObject
	migration                     *migrationObject
}

func (c migrationIntentCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case cc.API == nil:
		return errors.New("the check writes through the console's routes, and the run has no console session")
	case len(cc.Regions) == 0:
		return errors.New("the run knows no region")
	}
	src, err := readMigrationSource(c.env(migrationSourceEnv))
	if err != nil {
		return err
	}
	now := c.now().UTC()
	run := strings.ToLower(NewRunID(now))
	base := "mig-g09-" + run[9:15] + run[len(run)-4:]
	object := func(kind, typ, resource, name string) *migrationObject {
		return &migrationObject{kind: kind, typ: typ, resource: resource + migrationGroup, name: name}
	}
	r := &migrationRun{c: c, cc: cc, region: cc.Regions[0], src: src, at: now.Add(migrationCutover).Truncate(time.Second),
		provider:  object("source-providers", "SourceProvider", "sourceproviders", base),
		network:   object("network-maps", "NetworkMap", "networkmaps", base+"-net"),
		disk:      object("storage-maps", "StorageMap", "storagemaps", base+"-disk"),
		plan:      object("plans", "MigrationPlan", "migrationplans", base+"-plan"),
		migration: object("migrations", "Migration", "migrations", base+"-run")}
	defer r.cleanup(ctx, rec)
	_ = checkStep(rec, migrationIntentID, 1, "a source provider and its network and storage maps are written through the routes", func(ev Evidence) error { return r.sources(ctx, ev) }) &&
		checkStep(rec, migrationIntentID, 2, "a plan naming an unknown flavor is refused with the flavors the Sovereign knows", func(ev Evidence) error { return r.refused(ctx, ev) }) &&
		checkStep(rec, migrationIntentID, 3, "the plan is written with a known flavor", func(ev Evidence) error {
			return r.write(ctx, ev, r.plan, r.planSpec(r.flavor))
		}) &&
		checkStep(rec, migrationIntentID, 4, "the provider, the maps and the plan are files in Git, applied with the change of their write and Ready", func(ev Evidence) error {
			for _, o := range []*migrationObject{r.provider, r.network, r.disk, r.plan} {
				if err := r.applied(ctx, ev, o); err != nil {
					return err
				}
			}
			return nil
		}) &&
		checkStep(rec, migrationIntentID, 5, "a migration created through the route is a file in Git, applied and Ready", func(ev Evidence) error { return r.create(ctx, ev) }) &&
		checkStep(rec, migrationIntentID, 6, "a cutover set through the route is in the file and reaches the live migration", func(ev Evidence) error { return r.cutover(ctx, ev) })
	return nil
}

// sources ensures the Organization, reads the writer region and writes the
// provider and the two maps.
func (r *migrationRun) sources(ctx context.Context, ev Evidence) error {
	if err := EnsureOrganization(ctx, r.cc, migrationOrg); err != nil {
		return err
	}
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", migrationNS, "get", migrationController,
		"-o", `jsonpath={.spec.template.spec.containers[*].env[?(@.name=="WRITER_REGION")].value}`)
	if err != nil {
		return fmt.Errorf("read the writer region of %s in region %s: %w", migrationController, r.region.ID, err)
	}
	r.writer, ev["writer_region"] = strings.TrimSpace(string(out)), strings.TrimSpace(string(out))
	if r.writer == "" {
		return fmt.Errorf("%s names no WRITER_REGION: a plan has no region to target", migrationController)
	}
	s := r.src
	writes := []struct {
		o    *migrationObject
		spec map[string]any
	}{
		{r.provider, map[string]any{"type": "vsphere", "url": s.URL, "thumbprint": s.Thumbprint,
			"credentials":  map[string]any{"name": s.Credentials.Name, "epoch": s.Credentials.Epoch},
			"diskLibrary":  map[string]any{"image": s.DiskLibrary},
			"networkCIDRs": s.NetworkCIDRs}},
		{r.network, map[string]any{"provider": r.provider.name, "map": []any{map[string]any{
			"source":      map[string]any{"id": s.Network.ID, "name": s.Network.Name},
			"destination": map[string]any{"type": "subnet", "subnetId": s.Subnet.ID, "cidr": s.Subnet.CIDR}}}}},
		{r.disk, map[string]any{"provider": r.provider.name, "map": []any{map[string]any{
			"source":      map[string]any{"id": s.Datastore.ID, "name": s.Datastore.Name},
			"destination": map[string]any{"storageClass": s.StorageClass}}}}},
	}
	for _, w := range writes {
		if err := r.write(ctx, ev, w.o, w.spec); err != nil {
			return err
		}
	}
	return nil
}

func (r *migrationRun) planSpec(flavor string) map[string]any {
	return map[string]any{"provider": r.provider.name, "type": "cold",
		"target": map[string]any{"route": "cloud-server", "region": r.writer, "organization": migrationOrg},
		"map":    map[string]any{"network": r.network.name, "storage": r.disk.name},
		"vms":    []any{map[string]any{"id": r.src.Machine.ID, "name": r.src.Machine.Name, "flavor": flavor}}}
}

// put writes one object through its route.
func (r *migrationRun) put(ctx context.Context, o *migrationObject, spec map[string]any) (*api.Response, error) {
	res, err := r.cc.API.Do(ctx, http.MethodPut, o.path(), map[string]any{"spec": spec})
	if err != nil {
		return nil, err
	}
	o.written = o.written || res.Status >= 200 && res.Status < 300
	return res, nil
}

// accepted requires HTTP 202 with a change identifier the run was not
// answered before, and records it as the object's change.
func (r *migrationRun) accepted(ev Evidence, o *migrationObject, what string, res *api.Response) error {
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("%s: HTTP %d (want 202): %s", what, res.Status, api.Snippet(res.Body))
	}
	id := res.Header.Get("Catalyst-Change-Id")
	ev[o.typ+" "+o.name] = id
	if id == "" {
		return fmt.Errorf("%s answered HTTP 202 with no Catalyst-Change-Id: the route did not commit", what)
	}
	if id == o.change {
		return fmt.Errorf("%s answered change %q, the change of the earlier write: it made no commit of its own", what, id)
	}
	o.change = id
	return nil
}

func (r *migrationRun) write(ctx context.Context, ev Evidence, o *migrationObject, spec map[string]any) error {
	res, err := r.put(ctx, o, spec)
	if err != nil {
		return err
	}
	return r.accepted(ev, o, "PUT "+o.path(), res)
}

// refused writes the plan with an unknown flavor; the route must refuse it
// and name the flavors it knows, the first of which the plan then uses.
func (r *migrationRun) refused(ctx context.Context, ev Evidence) error {
	res, err := r.put(ctx, r.plan, r.planSpec(migrationNoFlavor))
	if err != nil {
		return err
	}
	ev["http"] = res.Status
	if res.Status != http.StatusUnprocessableEntity {
		return fmt.Errorf("PUT %s with flavor %s: HTTP %d (want 422): %s", r.plan.path(), migrationNoFlavor, res.Status, api.Snippet(res.Body))
	}
	var v struct {
		Error   string   `json:"error"`
		Flavors []string `json:"flavors"`
	}
	if err := res.JSON(&v); err != nil {
		return err
	}
	ev["error"], ev["flavors"] = v.Error, v.Flavors
	switch {
	case v.Error != "flavor-unknown":
		return fmt.Errorf("the refusal names error %q (want flavor-unknown): %s", v.Error, api.Snippet(res.Body))
	case len(v.Flavors) == 0 || v.Flavors[0] == "":
		return errors.New("the refusal names no flavor the Sovereign knows: a plan has no flavor to use")
	case slices.Contains(v.Flavors, migrationNoFlavor):
		return fmt.Errorf("the refusal lists the refused flavor %s among those the Sovereign knows", migrationNoFlavor)
	}
	r.flavor = v.Flavors[0]
	return nil
}

// fromGit reads the file of o from the fleet repository with the Git host
// and token of catalyst-api, and requires its kind, name and change.
func (r *migrationRun) fromGit(ctx context.Context, ev Evidence, o *migrationObject) (migrationFile, error) {
	var f migrationFile
	path := "clusters/$SOVEREIGN_FQDN/intent/migration/" + o.kind + "/" + o.name + ".yaml"
	read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/raw/" + path + `?ref=main"`
	raw, err := r.c.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
	if err != nil {
		return f, fmt.Errorf("read %s of %s from Git: %w", path, orgFleetRepo, err)
	}
	out, err := r.c.kubectl(r.region, ctx, bytes.NewReader(raw), "create", "--dry-run=client", "-f", "-", "-o", "json")
	if err == nil {
		err = json.Unmarshal(out, &f)
	}
	if err != nil {
		return f, fmt.Errorf("decode %s of %s: %w", path, orgFleetRepo, err)
	}
	ev["file "+o.name] = f.change()
	switch {
	case f.Kind != o.typ || f.Metadata.Name != o.name:
		return f, fmt.Errorf("the file %s holds %s %q (want %s %q)", path, f.Kind, f.Metadata.Name, o.typ, o.name)
	case f.change() != o.change:
		return f, fmt.Errorf("the file %s carries change %q and the write answered change %q: it is not the file of the write", path, f.change(), o.change)
	}
	return f, nil
}

// live waits until the live object carries the change of its last write and
// meets want.
func (r *migrationRun) live(ctx context.Context, ev Evidence, o *migrationObject, want func(migrationFile) (bool, string)) error {
	last, err := poll(ctx, r.c.wait, r.c.every, func() (bool, string, error) {
		out, err := r.c.kubectl(r.region, ctx, nil, "-n", migrationNS, "get", o.resource, o.name, "-o", "json")
		if err != nil {
			return false, "not read: " + trunc(err.Error(), 200), nil
		}
		var f migrationFile
		if err := json.Unmarshal(out, &f); err != nil {
			return false, "not decoded: " + err.Error(), nil
		}
		if f.change() != o.change {
			return false, "change " + f.change(), nil
		}
		ok, state := want(f)
		return ok, "change " + f.change() + ", " + state, nil
	})
	ev["live "+o.name] = last
	if err != nil {
		return fmt.Errorf("the live %s %s/%s in region %s: %w", o.typ, migrationNS, o.name, r.region.ID, err)
	}
	return nil
}

func (r *migrationRun) applied(ctx context.Context, ev Evidence, o *migrationObject) error {
	if _, err := r.fromGit(ctx, ev, o); err != nil {
		return err
	}
	return r.live(ctx, ev, o, migrationFile.ready)
}

func (r *migrationRun) create(ctx context.Context, ev Evidence) error {
	path := "/api/v1/migration/plans/" + url.PathEscape(r.plan.name) + "/migrations"
	res, err := r.cc.API.Do(ctx, http.MethodPost, path, map[string]any{"name": r.migration.name})
	if err != nil {
		return err
	}
	r.migration.written = res.Status >= 200 && res.Status < 300
	if err := r.accepted(ev, r.migration, "POST "+path, res); err != nil {
		return err
	}
	f, err := r.fromGit(ctx, ev, r.migration)
	if err != nil {
		return err
	}
	if f.Spec.Plan != r.plan.name {
		return fmt.Errorf("the file of the migration %s names plan %q (want %q)", r.migration.name, f.Spec.Plan, r.plan.name)
	}
	return r.live(ctx, ev, r.migration, migrationFile.ready)
}

func (r *migrationRun) cutover(ctx context.Context, ev Evidence) error {
	path := "/api/v1/migration/migrations/" + url.PathEscape(r.migration.name) + "/cutover"
	at := r.at.Format(time.RFC3339)
	ev["cutover"] = at
	res, err := r.cc.API.Do(ctx, http.MethodPost, path, map[string]any{"at": at})
	if err != nil {
		return err
	}
	if err := r.accepted(ev, r.migration, "POST "+path, res); err != nil {
		return err
	}
	holds := func(f migrationFile) (bool, string) {
		t, err := time.Parse(time.RFC3339, f.Spec.Cutover)
		return err == nil && t.Equal(r.at), "cutover " + nonEmpty(f.Spec.Cutover, "absent")
	}
	f, err := r.fromGit(ctx, ev, r.migration)
	if err != nil {
		return err
	}
	if ok, state := holds(f); !ok {
		return fmt.Errorf("the file of the migration %s holds %s (want cutover %s)", r.migration.name, state, at)
	}
	return r.live(ctx, ev, r.migration, holds)
}

// cleanup deletes through the routes what the run wrote, the migration
// first and the provider last, whatever the steps gave.
func (r *migrationRun) cleanup(ctx context.Context, rec StepRecorder) {
	var written []*migrationObject
	for _, o := range []*migrationObject{r.migration, r.plan, r.disk, r.network, r.provider} {
		if o.written {
			written = append(written, o)
		}
	}
	if len(written) == 0 {
		return
	}
	checkStep(rec, migrationIntentID, 7, "what the check wrote is deleted through the routes", func(ev Evidence) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		var errs []error
		for _, o := range written {
			last, err := poll(cleanup, r.c.gone, r.c.every, func() (bool, string, error) {
				res, err := r.cc.API.Do(cleanup, http.MethodDelete, o.path(), nil)
				switch {
				case err != nil:
					return false, err.Error(), nil
				case res.Status == http.StatusConflict: // still in use while the object that names it goes
					return false, "HTTP 409: " + api.Snippet(res.Body), nil
				case res.Status == http.StatusOK, res.Status == http.StatusAccepted, res.Status == http.StatusNoContent, res.Status == http.StatusNotFound:
					return true, fmt.Sprintf("HTTP %d", res.Status), nil
				}
				return false, "", fmt.Errorf("HTTP %d (want 200, 202, 204 or 404): %s", res.Status, api.Snippet(res.Body))
			})
			ev["delete "+o.name] = last
			if err != nil {
				errs = append(errs, fmt.Errorf("DELETE %s: %w", o.path(), err))
			}
		}
		return errors.Join(errs...)
	})
}
