package suite

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// TestMigrationCopy_FreesTheMachineForTheLandCheck runs the copy and the land
// check in the order of docs/ledger/gates.yaml in one run against one fake
// cluster. The copy check ends its Migration when the check ends, by each
// rule of the controller that frees a machine, so the land check that runs
// next gets the machine. A Migration that keeps the machine after its cancel
// fails the copy check, and the land check finds the machine busy.
func TestMigrationCopy_FreesTheMachineForTheLandCheck(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(migrationRepo, "docs", "ledger", "gates.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	copyAt, landAt := slices.Index(lines, "- id: "+migrationCopyID), slices.Index(lines, "- id: "+migrationLandID)
	if copyAt < 0 || landAt < copyAt {
		t.Fatalf("docs/ledger/gates.yaml lists %s at line %d and %s at line %d, want the copy first", migrationCopyID, copyAt+1, migrationLandID, landAt+1)
	}
	for _, tc := range []struct {
		onCancel string
		free     bool
	}{{"", true}, {"machine", true}, {"phase", true}, {"deleting", true}, {"removed", true}, {"other", false}, {"ignored", false}} {
		t.Run("cancel "+nonEmpty(tc.onCancel, "ends"), func(t *testing.T) {
			c := newMigrationCluster()
			c.onCancel = tc.onCancel
			atEnd = nil
			t.Setenv(fakeKubectlEnv, "none")
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			m := &Manifest{Checks: []ManifestCheck{entry(migrationCopyID, StateExpectedFail), entry(migrationLandID, StateExpectedFail)}}
			r.runChecks(context.Background(), m, []Check{migrationCopyCheck{env: c.env()}, migrationLandCheck{env: c.env()}},
				&CheckContext{RepoRoot: migrationRepo, Regions: fakeRegions(t)}, true)
			r.runAtEnd(context.Background())
			got := migrationSteps(r)
			if !tc.free {
				if !strings.Contains(got["MIG-G01.5"], "frees machine "+migrationVM+": not reached within") ||
					!strings.Contains(got["MIG-G02.3"], "MachineBusy") || !strings.Contains(got["MIG-G02.3"], `the Migration "copy-`) {
					t.Errorf("a machine the copy kept: step MIG-G01.5 %q, step MIG-G02.3 %q, want both to fail on the busy machine", got["MIG-G01.5"], got["MIG-G02.3"])
				}
				return
			}
			if f := failedSteps(r); len(f) != 0 {
				t.Fatalf("failed steps: %v", f)
			}
			for _, id := range []string{"MIG-G01.5", "MIG-G02.3", "MIG-G02.4", "MIG-G02.5"} {
				if got[id] != string(Pass) {
					t.Errorf("step %s: %q", id, got[id])
				}
			}
			if left := c.leftBehind(); len(left) != 0 {
				t.Errorf("the run left behind %v", left)
			}
		})
	}
}

func TestMigrationCopy_InstallsTheReleaseCopiesTheDiskAndLeavesNothing(t *testing.T) {
	c := newMigrationCluster()
	r := runMigration(t, migrationCopyCheck{env: c.env()}, migrationRepo)
	if f := failedSteps(r); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
	got := migrationSteps(r)
	for _, id := range []string{"MIG-G01.1", "MIG-G01.2", "MIG-G01.3", "MIG-G01.4", "MIG-G01.5", "MIG-G01.end-pool", "MIG-G01.end-" + migrationRelease, "MIG-G01.end-" + migrationKinds,
		"MIG-G01.end-" + migrationProvider, "MIG-G01.end-" + migrationStorageMap, "MIG-G01.end-" + migrationNetworkMap, "MIG-G01.end-" + migrationPlan} {
		if got[id] != string(Pass) {
			t.Errorf("step %s: %q", id, got[id])
		}
	}
	if left := c.leftBehind(); len(left) != 0 {
		t.Errorf("the run left behind %v", left)
	}
	if _, pooled := c.objects[migrationKey("node", "", "worker-1")]["metadata"].(obj)["labels"].(obj)[migrationPoolLabel]; pooled {
		t.Error("worker-1 is still in the migration pool")
	}
	if !strings.Contains(c.release, `writerRegion: "region-b"`) || strings.Contains(c.release, "${") {
		t.Errorf("the release applied does not write in region-b with every variable set:\n%s", c.release)
	}
	if !strings.Contains(c.kinds, "\n    namespace: "+migrationNS+"\n") || strings.Contains(c.kinds, "${") {
		t.Errorf("the platform's part applied is not for the product's namespace:\n%s", c.kinds)
	}
	chart, err := os.ReadFile(filepath.Join(migrationRepo, migrationChartFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(chart), "\n") {
		if strings.HasPrefix(line, "version: ") && !strings.Contains(c.release, "\n      "+line+"\n") {
			t.Errorf("the release applied does not install the chart's %s:\n%s", line, c.release)
		}
	}
	// A chart moved past the pin of the release file is the chart installed.
	moved := newMigrationCluster()
	if f := failedSteps(runMigration(t, migrationCopyCheck{env: moved.env()}, migrationRepoWith(t, "name: bp-vm-migration\nversion: \"0.1.99\"\n", true))); len(f) != 0 {
		t.Fatalf("failed steps with a moved chart: %v", f)
	}
	if !strings.Contains(moved.release, "\n      version: 0.1.99\n") || strings.Count(moved.release, "version:") != 1 {
		t.Errorf("the release applied does not install the moved chart 0.1.99:\n%s", moved.release)
	}
	cancel := "patch " + resMigration + " " + c.createdOf(resMigration)[0].Name() + ` --type merge -p {"spec": {"cancel": ["` + migrationVM + `"]}}`
	if !slices.ContainsFunc(c.calls, func(call string) bool { return strings.HasSuffix(call, cancel) }) {
		t.Errorf("the check did not cancel its Migration with %q: %v", cancel, c.calls)
	}
	if !strings.Contains(strings.Join(c.calls, "\n"), "label node worker-1 "+migrationPoolLabel+"=migration") {
		t.Errorf("the worker node was not put in the pool: %v", c.calls)
	}
	networks, storages, plans := c.createdOf(resNetworkMap), c.createdOf(resStorageMap), c.createdOf(resPlan)
	if len(networks) != 1 || len(storages) != 1 || len(plans) != 1 {
		t.Fatalf("created %d network maps, %d storage maps, %d plans, want one each", len(networks), len(storages), len(plans))
	}
	if cidr := networks[0].Objects("spec", "map")[0].Str("destination", "cidr"); cidr != "10.0.0.0/24" {
		t.Errorf("the network map lands on %q, want the node network 10.0.0.0/24", cidr)
	}
	if class := storages[0].Objects("spec", "map")[0].Str("destination", "storageClass"); class != "local-path" {
		t.Errorf("the storage map writes to %q, want the default class local-path", class)
	}
	plan := plans[0]
	if plan.Str("spec", "target", "region") != "region-b" || plan.Str("spec", "provider") == "" {
		t.Errorf("the plan does not land in the writer region region-b: %v", plan)
	}
	if disks := plan.Objects("spec", "vms")[0].Objects("disks"); len(disks) != 1 || disks[0].Str("sha256") != migrationDiskSHA256 || disks[0].Str("url") != migrationDiskURL {
		t.Errorf("the plan does not copy the fixture disk with its sum: %v", disks)
	}
	migrations := c.createdOf(resMigration)
	if len(migrations) != 1 || migrations[0].Get("spec", "cutover") != nil {
		t.Errorf("the copy must run with no cutover time: %v", migrations)
	}
	jobs := c.createdOf("job")
	if len(jobs) != 1 {
		t.Fatalf("created %d Jobs, want one", len(jobs))
	}
	pod := kube.Object(jobs[0].Get("spec", "template", "spec").(obj))
	if pod.Get("securityContext", "runAsNonRoot") != true || pod.Objects("volumes")[0].Str("persistentVolumeClaim", "claimName") != migrations[0].Name()+"-disk-0" ||
		pod.Objects("volumes")[0].Get("persistentVolumeClaim", "readOnly") != true {
		t.Errorf("the hash Job does not read the written claim read-only as a user that is not root: %v", pod)
	}
	for _, ct := range pod.Objects("containers") {
		if ct.Str("image") != "registry.local/vm-migration-worker:1" || ct.Objects("volumeMounts")[0].Get("readOnly") != true {
			t.Errorf("container %s does not run the worker image with the disk read-only: %v", ct.Str("name"), ct)
		}
	}
}

// A function test that passed after Flux gave up leaves TestSuccess False and the
// phase Failed on the release: its Job decides, so the check is green.
func TestMigrationCopy_AFunctionTestThatPassedLateIsGreen(t *testing.T) {
	c := newMigrationCluster()
	c.releaseConditions, c.hookPhase = kubeConditions("Ready", "True", "TestSuccess", "False"), "Failed"
	if f := failedSteps(runMigration(t, migrationCopyCheck{env: c.env()}, migrationRepo)); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
}

func TestMigrationCopy_FailuresNameTheirCauseAndCleanUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(c *migrationCluster)
		repo     string
		step     string
		want     string
		notAfter string // a step that must not run
	}{
		{"the release is stalled", func(c *migrationCluster) {
			c.releaseConditions = kubeConditions("Ready", "False", "Stalled", "True")
		}, "", "MIG-G01.1", "Stalled=True", "MIG-G01.2"},
		{"the function test failed", func(c *migrationCluster) { c.testJob = "failed" }, "", "MIG-G01.1",
			"it is fail: function-test Job " + migrationNS + "/" + migrationFunctionTest + " failed", "MIG-G01.2"},
		{"the function test still fails after Flux gave up", func(c *migrationCluster) { c.testJob, c.hookPhase = "running", "Failed" }, "", "MIG-G01.1",
			"not reached within 16m0s; last state: test hook " + migrationFunctionTest + ": function-test Job", "MIG-G01.2"},
		{"the Job of the function test is gone", func(c *migrationCluster) { c.testJob = "gone" }, "", "MIG-G01.1", "does not exist", "MIG-G01.2"},
		{"the release never gets Ready", func(c *migrationCluster) {
			c.releaseConditions = kubeConditions("Ready", "False")
		}, "", "MIG-G01.1", "Ready: not reached within 16m0s; last state: Ready=False Fixture", "MIG-G01.2"},
		{"the release records no test hook", func(c *migrationCluster) { c.noHooks = true }, "", "MIG-G01.1",
			"last state: status.history holds no revision", "MIG-G01.2"},
		{"the release records another test hook", func(c *migrationCluster) { c.hookName = "other" }, "", "MIG-G01.1",
			"does not record the test hook " + migrationFunctionTest, "MIG-G01.2"},
		{"a read of the release fails during the wait", func(c *migrationCluster) {
			reads := 0
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get "+resHelmRelease+" "+migrationRelease+" ") {
					if reads++; reads > 1 {
						return "etcdserver: request timed out"
					}
				}
				return ""
			}
		}, "", "MIG-G01.1", "Ready: [", "MIG-G01.2"},
		{"the cancel is refused", func(c *migrationCluster) {
			c.fault = func(call string) string {
				if strings.Contains(call, `"cancel"`) {
					return "admission webhook denied the request"
				}
				return ""
			}
		}, "", "MIG-G01.5", "cancel Migration copy-", ""},
		{"a read of the canceled Migration fails", func(c *migrationCluster) {
			canceled := false
			c.fault = func(call string) string {
				canceled = canceled || strings.Contains(call, `"cancel"`)
				if canceled && strings.HasPrefix(call, "get "+resMigration+" ") {
					return "etcdserver: request timed out"
				}
				return ""
			}
		}, "", "MIG-G01.5", "frees machine " + migrationVM + ": [", ""},
		{"the canceled Migration keeps the machine", func(c *migrationCluster) { c.onCancel = "ignored" }, "", "MIG-G01.5",
			"frees machine " + migrationVM + ": not reached within", ""},
		{"the release renders no controller", func(c *migrationCluster) { c.noController = true }, "", "MIG-G01.1", "images.controller unset", "MIG-G01.2"},
		{"the controller names no worker image", func(c *migrationCluster) {
			c.installRelease()
			kube.Object(c.objects[migrationKey("deployment", migrationNS, migrationController)]).Objects("spec", "template", "spec", "containers")[0]["env"] = []any{}
		}, "", "MIG-G01.1", "the controller has no WORKER_IMAGE", "MIG-G01.2"},
		{"the variables cannot be read", func(c *migrationCluster) {
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get configmap sovereign-variables ") {
					return "the variables read timed out"
				}
				return ""
			}
		}, "", "MIG-G01.1", "the variables read timed out", "MIG-G01.2"},
		{"the release is gone during the wait", func(c *migrationCluster) {
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get "+resHelmRelease+" ") {
					return "Error from server (NotFound): helmreleases not found"
				}
				return ""
			}
		}, "", "MIG-G01.1", "Ready: not reached within 16m0s; last state: absent", "MIG-G01.2"},
		{"a read of the storage map fails during the wait", func(c *migrationCluster) {
			reads := 0
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get "+resStorageMap+" ") {
					if reads++; reads > 1 {
						return "etcdserver: request timed out"
					}
				}
				return ""
			}
		}, "", "MIG-G01.2", migrationStorageMap + " Ready: [", "MIG-G01.3"},
		{"the storage map is gone during the wait", func(c *migrationCluster) {
			reads := 0
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get "+resStorageMap+" ") {
					if reads++; reads > 1 {
						return "Error from server (NotFound): storagemaps not found"
					}
				}
				return ""
			}
		}, "", "MIG-G01.2", migrationStorageMap + " Ready: not reached within 2m0s; last state: absent", "MIG-G01.3"},
		{"the cluster is unreachable", func(c *migrationCluster) { c.broken = "connection refused" }, "", "MIG-G01.1", "connection refused", "MIG-G01.2"},
		{"the release file is absent", func(*migrationCluster) {}, "tempdir", "MIG-G01.1", "the release of the local pack", "MIG-G01.2"},
		{"the chart file is absent", func(*migrationCluster) {}, "no chart", "MIG-G01.1", "the chart of the release", "MIG-G01.2"},
		{"the chart names no version", func(*migrationCluster) {}, "unversioned chart", "MIG-G01.1", migrationChartFile + " names no version", "MIG-G01.2"},
		{"the release pins no version", func(*migrationCluster) {}, "unpinned release", "MIG-G01.1", migrationReleaseFile + " has 0 version lines", "MIG-G01.2"},
		{"no default storage class", func(c *migrationCluster) {
			delete(c.objects, migrationKey("storageclass", "", "local-path"))
		}, "", "MIG-G01.2", "the cluster has no default storage class", "MIG-G01.3"},
		{"the storage map is not Ready", func(c *migrationCluster) { c.notReady = resStorageMap }, "", "MIG-G01.2", "DatastoreNotFound", "MIG-G01.3"},
		{"the machine fails", func(c *migrationCluster) { c.machine = "failed" }, "", "MIG-G01.3", "SourceNotDescribable", "MIG-G01.4"},
		{"the copy never ends", func(c *migrationCluster) { c.machine = "running" }, "", "MIG-G01.3", "not reached within 30m0s; last state: phase=Running", "MIG-G01.4"},
		{"the machine records two disks", func(c *migrationCluster) {
			c.disks = []any{obj{"claim": "disk-0", "volume": "pv-0"}, obj{"claim": "disk-1", "volume": "pv-1"}}
		}, "", "MIG-G01.3", "the machine records 2 disks, want one with its claim", "MIG-G01.4"},
		{"the disk records no claim", func(c *migrationCluster) { c.disks = []any{obj{"claim": "", "volume": "pv-0"}} }, "", "MIG-G01.3",
			"the machine records 1 disks, want one with its claim", "MIG-G01.4"},
		{"the hash Job fails", func(c *migrationCluster) { c.jobFails = true }, "", "MIG-G01.4", "Failed=True", ""},
		{"the disk is not raw", func(c *migrationCluster) { c.info = `{"format": "qcow2", "virtual-size": 2147483648}` }, "", "MIG-G01.4", `the written disk is "qcow2", want raw`, ""},
		{"the disk has another sum", func(c *migrationCluster) { c.hash = migrationDiskSHA256 + "  /target/disk.img" }, "", "MIG-G01.4", "the written disk has SHA-256 " + migrationDiskSHA256, ""},
		{"the hash container printed nothing", func(c *migrationCluster) { c.hash = "\n" }, "", "MIG-G01.4", "sha256sum printed nothing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMigrationCluster()
			tc.set(c)
			repo := migrationRepo
			switch tc.repo {
			case "tempdir":
				repo = t.TempDir()
			case "no chart":
				repo = migrationRepoWith(t, "", true)
			case "unversioned chart":
				repo = migrationRepoWith(t, "name: bp-vm-migration\n", true)
			case "unpinned release":
				repo = migrationRepoWith(t, "version: 0.1.99\n", false)
			}
			r := runMigration(t, migrationCopyCheck{env: c.env()}, repo)
			got := migrationSteps(r)
			if !strings.HasPrefix(got[tc.step], string(Fail)+": ") || !strings.Contains(got[tc.step], tc.want) {
				t.Errorf("step %s: %q, want a failure naming %q", tc.step, got[tc.step], tc.want)
			}
			if _, ran := got[tc.notAfter]; ran && tc.notAfter != "" {
				t.Errorf("step %s ran after the failure of %s", tc.notAfter, tc.step)
			}
			if c.broken == "" {
				if left := c.leftBehind(); len(left) != 0 {
					t.Errorf("the failed run left behind %v", left)
				}
			}
		})
	}
}

// migrationRepoWith is a tree with the release file of this repository, its
// version line dropped unless pinned, and a chart file of the given text, none
// when empty.
func migrationRepoWith(t *testing.T, chart string, pinned bool) string {
	t.Helper()
	release, err := os.ReadFile(filepath.Join(migrationRepo, migrationReleaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if !pinned {
		var kept []string
		for _, line := range strings.Split(string(release), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "version:") {
				kept = append(kept, line)
			}
		}
		release = []byte(strings.Join(kept, "\n"))
	}
	repo := t.TempDir()
	files := map[string]string{migrationReleaseFile: string(release)}
	for _, name := range []string{migrationKindsReleaseFile, migrationKindsChartFile} {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(migrationRepo, name)))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(raw)
	}
	if chart != "" {
		files[migrationChartFile] = chart
	}
	for name, text := range files {
		path := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

// The phases a Migration or its machine cannot leave are the ended ones of the
// controller's API; every other phase still holds the machine.
func TestMigrationEnded_ThePhasesNoMigrationLeaves(t *testing.T) {
	for _, phase := range []string{"Accepted", "RolledBack", "Failed", "Canceled"} {
		if !migrationEnded(phase) {
			t.Errorf("phase %s is not ended", phase)
		}
	}
	for _, phase := range []string{"", "Pending", "Running", "AwaitingCutover", "CuttingOver", "Landed", "RollingBack",
		"InitialCopy", "Syncing", "Fencing", "FinalSync", "Converting", "Landing", "Validating"} {
		if migrationEnded(phase) {
			t.Errorf("phase %q is ended", phase)
		}
	}
}
