package suite

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

func TestMigrationCopy_InstallsTheReleaseCopiesTheDiskAndLeavesNothing(t *testing.T) {
	c := newMigrationCluster()
	r := runMigration(t, migrationCopyCheck{env: c.env()}, migrationRepo)
	if f := failedSteps(r); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
	got := migrationSteps(r)
	for _, id := range []string{"MIG-G01.1", "MIG-G01.2", "MIG-G01.3", "MIG-G01.4", "MIG-G01.end-pool", "MIG-G01.end-" + migrationRelease,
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
		{"the function test failed", func(c *migrationCluster) {
			c.releaseConditions = kubeConditions("Ready", "True", "TestSuccess", "False")
		}, "", "MIG-G01.1", "the function test of the release did not pass: TestSuccess=False", "MIG-G01.2"},
		{"the release never gets Ready", func(c *migrationCluster) {
			c.releaseConditions = kubeConditions("Ready", "False")
		}, "", "MIG-G01.1", "Ready: not reached within 12m0s; last state: Ready=False Fixture", "MIG-G01.2"},
		{"the release renders no controller", func(c *migrationCluster) { c.noController = true }, "", "MIG-G01.1", "images.controller unset", "MIG-G01.2"},
		{"the cluster is unreachable", func(c *migrationCluster) { c.broken = "connection refused" }, "", "MIG-G01.1", "connection refused", "MIG-G01.2"},
		{"the release file is absent", func(*migrationCluster) {}, "tempdir", "MIG-G01.1", "the release of the local pack", "MIG-G01.2"},
		{"no default storage class", func(c *migrationCluster) {
			delete(c.objects, migrationKey("storageclass", "", "local-path"))
		}, "", "MIG-G01.2", "the cluster has no default storage class", "MIG-G01.3"},
		{"the storage map is not Ready", func(c *migrationCluster) { c.notReady = resStorageMap }, "", "MIG-G01.2", "DatastoreNotFound", "MIG-G01.3"},
		{"the machine fails", func(c *migrationCluster) { c.machine = "failed" }, "", "MIG-G01.3", "SourceNotDescribable", "MIG-G01.4"},
		{"the copy never ends", func(c *migrationCluster) { c.machine = "running" }, "", "MIG-G01.3", "not reached within 30m0s; last state: phase=Running", "MIG-G01.4"},
		{"the hash Job fails", func(c *migrationCluster) { c.jobFails = true }, "", "MIG-G01.4", "Failed=True", ""},
		{"the disk is not raw", func(c *migrationCluster) { c.info = `{"format": "qcow2", "virtual-size": 2147483648}` }, "", "MIG-G01.4", `the written disk is "qcow2", want raw`, ""},
		{"the disk has another sum", func(c *migrationCluster) { c.hash = migrationDiskSHA256 + "  /target/disk.img" }, "", "MIG-G01.4", "the written disk has SHA-256 " + migrationDiskSHA256, ""},
		{"the hash container printed nothing", func(c *migrationCluster) { c.hash = "\n" }, "", "MIG-G01.4", "sha256sum printed nothing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMigrationCluster()
			tc.set(c)
			repo := migrationRepo
			if tc.repo == "tempdir" {
				repo = t.TempDir()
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
