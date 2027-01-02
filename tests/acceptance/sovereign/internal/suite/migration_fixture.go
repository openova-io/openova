package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The fixture of the migration journeys MIG-G01 and MIG-G02 on the local pack.
// Either check may run first, so each one asks for the same fixture and gets
// what is already there: the vm-migration release with its function test
// passed, one node of the migration pool, and one image provider with its two
// maps and a cold plan of the fixture disk, all Ready. What a run creates it
// removes at the end of the run (AtEnd); what it found it leaves.
const (
	migrationNS          = "vm-migration-system"
	migrationReleaseNS   = "flux-system"
	migrationRelease     = "bp-vm-migration"
	migrationReleaseFile = "products/vm-migration/deploy/helmrelease.yaml"
	migrationChartFile   = "products/vm-migration/chart/Chart.yaml"
	// The platform's part: the definitions and every cluster-wide object.
	migrationKinds            = "bp-vm-migration-kinds"
	migrationKindsReleaseFile = "products/vm-migration/deploy/kinds-helmrelease.yaml"
	migrationKindsChartFile   = "platform/vm-migration-kinds/chart/Chart.yaml"
	migrationController       = "vm-migration-controller"
	migrationPoolLabel        = "catalyst.openova.io/pool"
	migrationTaint            = "openova.io/migration"
	migrationLabel            = "migration.openova.io/migration"
	migrationProvider         = "acceptance-image"
	migrationStorageMap       = "acceptance-storage"
	migrationNetworkMap       = "acceptance-network"
	migrationPlan             = "acceptance-debian"
	migrationVM               = "debian-12"
	migrationSourceID         = "image" // the one source entry of both maps
	// The test hook of the chart's function test, by the release name.
	migrationFunctionTest = "vm-migration-function-test"
	// The fixture disk: a published cloud image, its own sum, and the sum of
	// the raw disk it unpacks to, which is what the worker writes.
	migrationDiskURL    = "https://cloud.debian.org/images/cloud/bookworm/20261026-2643/debian-12-nocloud-amd64-20261026-2643.qcow2"
	migrationDiskSHA256 = "6e3b51890412842822d09925744543b8f60185fa73964efa7107a379457c8a20"
	migrationRawSHA256  = "7a4e0182d5588c2e6c9ad656023b76e74f37444827f555c03d5d058cba4367a9"
)

// The longest waits of the journeys, and the pause between two readings.
const (
	migrationReleaseWait = 16 * time.Minute
	migrationReadyWait   = 2 * time.Minute
	migrationCopyWait    = 30 * time.Minute
	migrationLandWait    = 30 * time.Minute
	migrationGoneWait    = 5 * time.Minute
	migrationPoll        = 5 * time.Second
	// How long a registry must refuse a chart without a break before the wait
	// ends: a registry refuses for a moment too, and Flux asks again within
	// seconds at first.
	migrationRefusedWait = 2 * time.Minute
)

// The resources the journeys read, fully qualified so that no other group
// with the same kind answers.
const (
	resHelmRelease = "helmrelease.helm.toolkit.fluxcd.io"
	resHelmChart   = "helmchart.source.toolkit.fluxcd.io"
	resProvider    = "sourceprovider.migration.openova.io"
	resStorageMap  = "storagemap.migration.openova.io"
	resNetworkMap  = "networkmap.migration.openova.io"
	resPlan        = "migrationplan.migration.openova.io"
	resMigration   = "migration.migration.openova.io"
	resWorkspace   = "workspace.opentofu.m.upbound.io"
)

// migrationEnv is what the journeys use of the world: kubectl, a clock, a
// pause and a TCP dial. The tests give fakes of all four. failed is what the
// checks of one run share: the waits for the release that ended without it.
type migrationEnv struct {
	failed  map[string]error
	kubectl kubectlFunc
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
	dial    func(ctx context.Context, address string) error
}

// migrationFailed is the failed of a real run: a process makes one run.
var migrationFailed = map[string]error{}

// migrationLive is the environment of a real run.
func migrationLive() migrationEnv {
	return migrationEnv{
		failed:  migrationFailed,
		kubectl: kube.Region.Run,
		now:     time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
		dial: dialTCP,
	}
}

// dialTCP opens and closes one TCP connection.
func dialTCP(ctx context.Context, address string) error {
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return conn.Close()
}

// migrationFixture is what one journey found or made ready.
type migrationFixture struct {
	region       kube.Region
	writerRegion string
	workerImage  string
}

// waitEnded is a wait that ended on a state of the cluster, not on a read that
// failed or a run that was stopped.
type waitEnded struct{ error }

// waitFor reads probe until it says done, the limit passes or ctx ends. A
// probe error ends the wait at once: it is a state the journey cannot leave.
// The error of a timeout names the last state read.
func (e migrationEnv) waitFor(ctx context.Context, limit time.Duration, what string, probe func() (bool, string, error)) error {
	deadline := e.now().Add(limit)
	for {
		done, state, err := probe()
		switch {
		case err != nil:
			return fmt.Errorf("%s: %w", what, err)
		case done:
			return nil
		case !e.now().Before(deadline):
			return waitEnded{fmt.Errorf("%s: not reached within %s; last state: %s", what, limit, nonEmpty(state, "nothing read"))}
		}
		if err := e.sleep(ctx, migrationPoll); err != nil {
			return fmt.Errorf("%s: %w; last state: %s", what, err, nonEmpty(state, "nothing read"))
		}
	}
}

// waitOnce is waitFor of a state of the release that the checks of a run share.
// When an earlier check waited for it in vain, this one reads once and fails
// with the error of that check. A read that failed is no such answer.
func (e migrationEnv) waitOnce(ctx context.Context, r kube.Region, what string, probe func() (bool, string, error)) error {
	key := r.ID + " " + what
	if failed := e.failed[key]; failed != nil {
		if done, _, err := probe(); err == nil && done {
			return nil
		}
		return failed
	}
	err := e.waitFor(ctx, migrationReleaseWait, what, probe)
	if ended := (waitEnded{}); errors.As(err, &ended) {
		e.failed[key] = err
	}
	return err
}

// run calls kubectl in the region with args, a namespace first when ns is set.
func (e migrationEnv) run(ctx context.Context, r kube.Region, stdin string, ns string, args ...string) ([]byte, error) {
	if ns != "" {
		args = append([]string{"-n", ns}, args...)
	}
	if stdin == "" {
		return e.kubectl(r, ctx, nil, args...)
	}
	return e.kubectl(r, ctx, strings.NewReader(stdin), args...)
}

// get reads one object. A missing object is (nil, false, nil).
func (e migrationEnv) get(ctx context.Context, r kube.Region, ns, resource, name string) (kube.Object, bool, error) {
	out, err := e.run(ctx, r, "", ns, "get", resource, name, "-o", "json")
	if err != nil {
		if isNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, false, fmt.Errorf("%s %s: %w", resource, name, err)
	}
	return o, true, nil
}

// list reads the objects of a resource, with extra selection arguments.
func (e migrationEnv) list(ctx context.Context, r kube.Region, ns, resource string, extra ...string) ([]kube.Object, error) {
	out, err := e.run(ctx, r, "", ns, append([]string{"get", resource, "-o", "json"}, extra...)...)
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", resource, err)
	}
	return l.Items, nil
}

// remove deletes one object and does not wait for it to go.
func (e migrationEnv) remove(ctx context.Context, r kube.Region, ns, resource, name string) error {
	_, err := e.run(ctx, r, "", ns, "delete", resource, name, "--ignore-not-found", "--wait=false")
	return err
}

func isNotFound(err error) bool { return err != nil && strings.Contains(err.Error(), "(NotFound)") }

// condition says whether o has condition t at status True, and describes it.
func condition(o kube.Object, t string) (bool, string) {
	status, reason, message, ok := o.Condition(t)
	if !ok {
		return false, t + " not set"
	}
	return status == "True", fmt.Sprintf("%s=%s %s: %s", t, status, reason, message)
}

// prepare makes the fixture ready, in steps <check>.1 and <check>.2, and
// reports whether both passed.
func (e migrationEnv) prepare(ctx context.Context, cc *CheckContext, rec StepRecorder, check string) (*migrationFixture, bool) {
	if len(cc.Regions) == 0 {
		rec.Step(check+".1", "the vm-migration release is installed", func(Evidence) error {
			return errors.New("the check needs one region")
		})
		return nil, false
	}
	f := &migrationFixture{region: cc.Regions[0]}
	if !checkStep(rec, check, 1, "the vm-migration release is Ready, its function test passed, and one node is in the migration pool", func(ev Evidence) error {
		return e.release(ctx, cc, f, ev, check)
	}) {
		return f, false
	}
	return f, checkStep(rec, check, 2, "the image provider, its storage and network maps and the plan of the fixture disk are Ready", func(ev Evidence) error {
		return e.objects(ctx, f, ev, check)
	})
}

// release installs the vm-migration release when it is absent, with the
// platform's part it depends on, waits for it and its function test, and puts
// one node in the migration pool.
func (e migrationEnv) release(ctx context.Context, cc *CheckContext, f *migrationFixture, ev Evidence, check string) error {
	r := f.region
	vars, err := e.sovereignVariables(ctx, r)
	if err != nil {
		return err
	}
	if vars["SOVEREIGN_WRITER_REGION_ID"] == "" {
		vars["SOVEREIGN_WRITER_REGION_ID"] = nonEmpty(vars["SOVEREIGN_PRIMARY_REGION"], r.ID)
	}
	f.writerRegion = vars["SOVEREIGN_WRITER_REGION_ID"]
	ev["writer_region"] = f.writerRegion
	_, found, err := e.get(ctx, r, migrationReleaseNS, resHelmRelease, migrationRelease)
	if err != nil {
		return err
	}
	ev["release_found"] = found
	if !found {
		_, kinds, err := e.get(ctx, r, migrationReleaseNS, resHelmRelease, migrationKinds)
		if err != nil {
			return err
		}
		// First in, last out: the clean-ups run in the reverse order.
		if !kinds {
			if ev["kinds_version"], err = e.install(ctx, cc, r, check, migrationKinds, migrationKindsReleaseFile, migrationKindsChartFile, vars); err != nil {
				return err
			}
		}
		if ev["chart_version"], err = e.install(ctx, cc, r, check, migrationRelease, migrationReleaseFile, migrationChartFile, vars); err != nil {
			return err
		}
	}
	if err := e.releaseReady(ctx, r); err != nil {
		return err
	}
	if err := e.functionTest(ctx, r, ev); err != nil {
		return err
	}
	if err := e.workerOf(ctx, f, ev); err != nil {
		return err
	}
	return e.pool(ctx, f, ev, check)
}

// releaseReady waits until the vm-migration release is Ready. The wait ends at
// once when Flux has given the release up, or when the registry does not hold
// the chart of the release or of the platform's part it waits for; it ends
// after migrationRefusedWait when the registry refuses that chart.
func (e migrationEnv) releaseReady(ctx context.Context, r kube.Region) error {
	refusedSince := map[string]time.Time{}
	return e.waitOnce(ctx, r, "HelmRelease "+migrationReleaseNS+"/"+migrationRelease+" Ready", func() (bool, string, error) {
		hr, ok, err := e.get(ctx, r, migrationReleaseNS, resHelmRelease, migrationRelease)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "absent", nil
		}
		if stalled, state := condition(hr, "Stalled"); stalled {
			return false, "", waitEnded{errors.New(state)}
		}
		ready, state := condition(hr, "Ready")
		if ready {
			return true, state, nil
		}
		releases := []kube.Object{hr}
		if _, reason, _, _ := hr.Condition("Ready"); reason == "DependencyNotReady" {
			kinds, ok, err := e.get(ctx, r, migrationReleaseNS, resHelmRelease, migrationKinds)
			switch {
			case err != nil:
				state += "; " + err.Error()
			case ok:
				releases = append(releases, kinds)
			}
		}
		for _, release := range releases {
			answer, why := e.chartFailure(ctx, r, release)
			if why != "" {
				state += "; " + why
			}
			if answer != chartRefused {
				delete(refusedSince, release.Name())
			} else if refusedSince[release.Name()].IsZero() {
				refusedSince[release.Name()] = e.now()
			}
			since := refusedSince[release.Name()]
			if answer == chartAbsent || !since.IsZero() && e.now().Sub(since) >= migrationRefusedWait {
				return false, "", waitEnded{errors.New(state)}
			}
		}
		return false, state, nil
	})
}

// The answers of a registry to the pull of a chart that no later pull of the
// run changes. Any other failure (a timeout, a server error) may pass.
const (
	chartAbsent  = "absent"  // it holds no such chart, or not this version of it
	chartRefused = "refused" // it refuses the credential of the cluster
)

// chartFailure reads from the HelmChart of a release why Flux cannot fetch the
// chart, and which answer of the registry that is. Both are empty while the
// chart is being fetched and once it is there, also when a later look at the
// registry fails: Flux installs the chart it has. A read that fails only adds
// its error to the state: the release itself is what the journey waits for.
//
// Flux gives every failed pull the one reason ChartPullError and sets no
// Stalled, so the registry's own answer decides: the source-controller ends
// the message with "<chart>:<version>: not found" on HTTP 404, and writes
// "response status code 401" or "403" on a refusal.
func (e migrationEnv) chartFailure(ctx context.Context, r kube.Region, release kube.Object) (answer, why string) {
	ns, name, ok := strings.Cut(release.Str("status", "helmChart"), "/")
	if !ok {
		return "", ""
	}
	hc, found, err := e.get(ctx, r, ns, resHelmChart, name)
	if err != nil {
		return "", err.Error()
	}
	if !found {
		return "", ""
	}
	version := hc.Str("spec", "version")
	failed, state := condition(hc, "FetchFailed")
	if !failed || hc.Str("status", "artifact", "revision") == version {
		return "", ""
	}
	why = "HelmChart " + ns + "/" + name + " " + state
	_, reason, message, _ := hc.Condition("FetchFailed")
	switch {
	case reason != "ChartPullError":
	case strings.HasSuffix(message, "/"+hc.Str("spec", "chart")+":"+version+": not found"):
		answer = chartAbsent
	case strings.Contains(message, "response status code 401"), strings.Contains(message, "response status code 403"):
		answer = chartRefused
	}
	return answer, why
}

// install applies one release file at the version of its chart in this tree,
// and removes the release at the end of the run. It returns that version.
func (e migrationEnv) install(ctx context.Context, cc *CheckContext, r kube.Region, check, name, releaseFile, chartFile string, vars map[string]string) (string, error) {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(cc.RepoRoot, filepath.FromSlash(releaseFile))))
	if err != nil {
		return "", fmt.Errorf("the release of the local pack: %w", err)
	}
	chart, err := os.ReadFile(filepath.Clean(filepath.Join(cc.RepoRoot, filepath.FromSlash(chartFile))))
	if err != nil {
		return "", fmt.Errorf("the chart of the release: %w", err)
	}
	doc, version, err := migrationReleaseOfChart(string(raw), string(chart), releaseFile, chartFile)
	if err != nil {
		return "", err
	}
	if _, err := e.run(ctx, r, rebuildSubstitute(doc, vars), "", "apply", "-f", "-"); err != nil {
		return "", fmt.Errorf("apply %s: %w", releaseFile, err)
	}
	e.atEnd(check, "the release "+name+" this run installed is removed", r, migrationReleaseNS, resHelmRelease, name)
	return version, nil
}

// functionTest waits until the function test of the release has passed. Its Job
// decides, as in the other checks (proofsAwaited): Flux writes the condition
// TestSuccess and the phase of the hook once, and both stay failed when the Job
// passes later. TestSuccess is also True for a chart that has no test at all, so
// the latest release must record the function test itself.
func (e migrationEnv) functionTest(ctx context.Context, r kube.Region, ev Evidence) error {
	return e.waitOnce(ctx, r, "the function test of HelmRelease "+migrationReleaseNS+"/"+migrationRelease, func() (bool, string, error) {
		hr, ok, err := e.get(ctx, r, migrationReleaseNS, resHelmRelease, migrationRelease)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "absent", nil
		}
		job, ok, err := e.get(ctx, r, migrationNS, "jobs.batch", migrationFunctionTest)
		if err != nil {
			return false, "", err
		}
		jobs := map[string]kube.Object{}
		if ok {
			jobs[migrationNS+"/"+migrationFunctionTest] = job
		}
		result, why := proofsAwaited(hr, jobs, e.now())
		ev["function_test"] = nonEmpty(why, result)
		switch result {
		case proofPending:
			return false, why, nil
		case proofPass:
			if hr.Objects("status", "history")[0].Get("testHooks", migrationFunctionTest) == nil {
				return false, "", fmt.Errorf("the latest release does not record the test hook %s", migrationFunctionTest)
			}
			return true, "", nil
		}
		return false, "", fmt.Errorf("it is %s: %s", result, why)
	})
}

// migrationReleaseOfChart is the release with the version of the chart in this
// tree in place of the one the release file pins. The release of the changes
// of the chart moves only the chart's own version, so the pin of the file may
// name an older chart, one without the function test.
func migrationReleaseOfChart(release, chart, releaseFile, chartFile string) (string, string, error) {
	version := ""
	for _, line := range strings.Split(chart, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "version:"); ok {
			version = strings.Trim(strings.TrimSpace(v), `"'`)
			break
		}
	}
	if version == "" {
		return "", "", fmt.Errorf("%s names no version", chartFile)
	}
	lines, pins := strings.Split(release, "\n"), 0
	for i, line := range lines {
		if rest := strings.TrimLeft(line, " "); strings.HasPrefix(rest, "version:") {
			lines[i] = line[:len(line)-len(rest)] + "version: " + version
			pins++
		}
	}
	if pins != 1 {
		return "", "", fmt.Errorf("%s has %d version lines, want the one chart version", releaseFile, pins)
	}
	return strings.Join(lines, "\n"), version, nil
}

// sovereignVariables reads the variables the kit substitutes. A cluster
// without them gives an empty set.
func (e migrationEnv) sovereignVariables(ctx context.Context, r kube.Region) (map[string]string, error) {
	cm, found, err := e.get(ctx, r, migrationReleaseNS, "configmap", "sovereign-variables")
	vars := map[string]string{}
	if !found {
		return vars, err
	}
	if data, ok := cm.Get("data").(map[string]any); ok {
		for k, v := range data {
			if s, ok := v.(string); ok {
				vars[k] = s
			}
		}
	}
	return vars, nil
}

// workerOf reads the worker image and pool from the controller's environment.
func (e migrationEnv) workerOf(ctx context.Context, f *migrationFixture, ev Evidence) error {
	d, found, err := e.get(ctx, f.region, migrationNS, "deployment", migrationController)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("deployment %s/%s is absent: the release rendered no controller (images.controller unset)", migrationNS, migrationController)
	}
	for _, c := range d.Objects("spec", "template", "spec", "containers") {
		for _, env := range c.Objects("env") {
			if env.Str("name") == "WORKER_IMAGE" {
				f.workerImage = env.Str("value")
			}
		}
	}
	ev["worker_image"] = f.workerImage
	if f.workerImage == "" {
		return errors.New("the controller has no WORKER_IMAGE")
	}
	return nil
}

// pool puts the first worker node in the migration pool when no node is in it.
func (e migrationEnv) pool(ctx context.Context, f *migrationFixture, ev Evidence, check string) error {
	nodes, err := e.list(ctx, f.region, "", "node")
	if err != nil {
		return err
	}
	first := ""
	for _, n := range nodes {
		if n.Str("metadata", "labels", migrationPoolLabel) == "migration" {
			ev["pool_node"] = n.Name()
			return nil
		}
		labels, _ := n.Get("metadata", "labels").(map[string]any)
		if _, cp := labels["node-role.kubernetes.io/control-plane"]; !cp && first == "" {
			first = n.Name()
		}
	}
	if first == "" && len(nodes) > 0 {
		first = nodes[0].Name()
	}
	if first == "" {
		return errors.New("the cluster lists no node")
	}
	if _, err := e.run(ctx, f.region, "", "", "label", "node", first, migrationPoolLabel+"=migration"); err != nil {
		return err
	}
	ev["pool_node"] = first
	AtEnd(check, func(ctx context.Context, rec StepRecorder) {
		rec.Step(check+".end-pool", "node "+first+" leaves the migration pool this run put it in", func(Evidence) error {
			_, err := e.run(ctx, f.region, "", "", "label", "node", first, migrationPoolLabel+"-")
			return err
		})
	})
	return nil
}

// atEnd registers the removal of an object this run created.
func (e migrationEnv) atEnd(check, name string, r kube.Region, ns, resource, obj string) {
	AtEnd(check, func(ctx context.Context, rec StepRecorder) {
		rec.Step(check+".end-"+obj, name, func(Evidence) error {
			return e.remove(ctx, r, ns, resource, obj)
		})
	})
}

// objects applies the provider, the maps and the plan that are absent, and
// waits for all four to be Ready.
func (e migrationEnv) objects(ctx context.Context, f *migrationFixture, ev Evidence, check string) error {
	r := f.region
	class, err := e.defaultStorageClass(ctx, r)
	if err != nil {
		return err
	}
	cidr, err := e.nodeCIDR(ctx, r)
	if err != nil {
		return err
	}
	ev["storage_class"], ev["cidr"] = class, cidr
	docs := []struct{ resource, name, spec string }{
		{resProvider, migrationProvider, `{"type": "image"}`},
		{resStorageMap, migrationStorageMap, fmt.Sprintf(`{"provider": %q, "map": [{"source": {"id": %q, "name": %q},
		  "destination": {"storageClass": %q}}]}`, migrationProvider, migrationSourceID, migrationSourceID, class)},
		{resNetworkMap, migrationNetworkMap, fmt.Sprintf(`{"provider": %q, "map": [{"source": {"id": %q, "name": %q},
		  "destination": {"type": "subnet", "subnetId": "local", "cidr": %q}}]}`, migrationProvider, migrationSourceID, migrationSourceID, cidr)},
		{resPlan, migrationPlan, fmt.Sprintf(`{"provider": %q, "type": "cold",
		  "target": {"route": "cloud-server", "region": %q, "organization": "acceptance"},
		  "map": {"network": %q, "storage": %q},
		  "vms": [{"id": %q, "name": %q, "flavor": "small", "disks": [{"url": %q, "sha256": %q}]}]}`,
			migrationProvider, f.writerRegion, migrationNetworkMap, migrationStorageMap, migrationVM, migrationVM, migrationDiskURL, migrationDiskSHA256)},
	}
	for _, d := range docs {
		_, found, err := e.get(ctx, r, migrationNS, d.resource, d.name)
		if err != nil {
			return err
		}
		if found {
			continue
		}
		kind := strings.SplitN(d.resource, ".", 2)[0]
		doc := fmt.Sprintf(`{"apiVersion": "migration.openova.io/v1alpha1", "kind": %q,
		  "metadata": {"name": %q, "namespace": %q}, "spec": %s}`, kindOf(kind), d.name, migrationNS, d.spec)
		if _, err := e.run(ctx, r, doc, "", "apply", "-f", "-"); err != nil {
			return fmt.Errorf("apply %s %s: %w", kind, d.name, err)
		}
		e.atEnd(check, kind+" "+d.name+" this run created is removed", r, migrationNS, d.resource, d.name)
	}
	for _, d := range docs {
		if err := e.waitFor(ctx, migrationReadyWait, d.resource+" "+d.name+" Ready", func() (bool, string, error) {
			o, ok, err := e.get(ctx, r, migrationNS, d.resource, d.name)
			if err != nil {
				return false, "", err
			}
			if !ok {
				return false, "absent", nil
			}
			ready, state := condition(o, "Ready")
			return ready, state, nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// kindOf is the kind of a lower-case resource name of the migration group.
func kindOf(resource string) string {
	for _, k := range []string{"SourceProvider", "StorageMap", "NetworkMap", "MigrationPlan", "Migration"} {
		if strings.EqualFold(k, resource) {
			return k
		}
	}
	return resource
}

// defaultStorageClass names the storage class the cluster marks as default.
func (e migrationEnv) defaultStorageClass(ctx context.Context, r kube.Region) (string, error) {
	classes, err := e.list(ctx, r, "", "storageclass")
	if err != nil {
		return "", err
	}
	for _, c := range classes {
		if c.Str("metadata", "annotations", "storageclass.kubernetes.io/is-default-class") == "true" {
			return c.Name(), nil
		}
	}
	return "", errors.New("the cluster has no default storage class")
}

// nodeCIDR is the /24 of the first node's internal address: the subnet the
// local pack lands a machine in.
func (e migrationEnv) nodeCIDR(ctx context.Context, r kube.Region) (string, error) {
	nodes, err := e.list(ctx, r, "", "node")
	if err != nil {
		return "", err
	}
	for _, n := range nodes {
		for _, a := range n.Objects("status", "addresses") {
			if a.Str("type") != "InternalIP" {
				continue
			}
			ip, err := netip.ParseAddr(a.Str("address"))
			if err != nil || !ip.Is4() {
				continue
			}
			p, err := ip.Prefix(24)
			if err != nil {
				return "", err
			}
			return p.String(), nil
		}
	}
	return "", errors.New("no node has an IPv4 InternalIP")
}

// migrationPhase reads the phase of a Migration and the phases and errors of
// its machines, as one line.
func migrationPhase(m kube.Object) (string, string) {
	phase := m.Str("status", "phase")
	parts := []string{"phase=" + nonEmpty(phase, "none")}
	for _, vm := range m.Objects("status", "vms") {
		part := vm.Str("id") + "=" + vm.Str("phase")
		if msg := vm.Str("error", "message"); msg != "" {
			part += " (" + vm.Str("error", "reason") + ": " + msg + ")"
		}
		parts = append(parts, part)
	}
	return phase, strings.Join(parts, ", ")
}

// waitPhase waits until the Migration reaches want. A phase that cannot lead
// to want ends the wait with the machines' errors.
func (e migrationEnv) waitPhase(ctx context.Context, r kube.Region, name, want string, limit time.Duration) (kube.Object, error) {
	var last kube.Object
	err := e.waitFor(ctx, limit, "Migration "+name+" "+want, func() (bool, string, error) {
		m, ok, err := e.get(ctx, r, migrationNS, resMigration, name)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "absent", nil
		}
		last = m
		phase, state := migrationPhase(m)
		if phase == want {
			return true, state, nil
		}
		if migrationEnded(phase) {
			return false, state, errors.New(state)
		}
		return false, state, nil
	})
	return last, err
}

// startMigration creates a Migration of the fixture plan. With cutover the
// machine is landed at once; without it the run stops before cutover.
func (e migrationEnv) startMigration(ctx context.Context, r kube.Region, name string, cutover bool) error {
	spec := fmt.Sprintf(`{"plan": %q, "vms": [%q]`, migrationPlan, migrationVM)
	if cutover {
		spec += fmt.Sprintf(`, "cutover": %q`, e.now().UTC().Format(time.RFC3339))
	}
	doc := fmt.Sprintf(`{"apiVersion": "migration.openova.io/v1alpha1", "kind": "Migration",
	  "metadata": {"name": %q, "namespace": %q}, "spec": %s}}`, name, migrationNS, spec)
	_, err := e.run(ctx, r, doc, "", "create", "-f", "-")
	return err
}

// migrationName is a name of this run for a Migration or a Job.
func (e migrationEnv) migrationName(prefix string) string {
	return prefix + "-" + strings.ToLower(NewRunID(e.now()))
}
