package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// MIG-G01: a disk fetched and written by the worker is byte-identical to its
// source, proven by SHA-256, before conversion.
//
// On the local pack the journey installs the vm-migration release, waits for
// its function test, readies an image provider with its maps and a cold plan
// of a published cloud image, and starts a Migration with no cutover time. A
// cold run copies the disk and stops at AwaitingCutover, before the convert
// step touches it. A Job of the worker image then mounts the claim the copy
// wrote, read-only, and reads its format and its SHA-256: the disk must be raw
// and its sum the sum of the image unpacked to raw. The check then cancels its
// Migration and waits until it no longer holds the machine, so that MIG-G02,
// next in the manifest, gets the machine. Everything the run created is
// removed at the end of the run.
const migrationCopyID = "MIG-G01"

func init() { RegisterCheck(migrationCopyCheck{env: migrationLive()}) }

type migrationCopyCheck struct{ env migrationEnv }

func (migrationCopyCheck) ID() string { return migrationCopyID }

func (c migrationCopyCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	e := c.env
	f, ok := e.prepare(ctx, cc, rec, migrationCopyID)
	if !ok {
		return nil
	}
	r := f.region
	name := e.migrationName("copy")
	var claim string
	started := false
	if checkStep(rec, migrationCopyID, 3, "a cold Migration with no cutover time copies the disk and stops at AwaitingCutover", func(ev Evidence) error {
		ev["migration"] = name
		if err := e.startMigration(ctx, r, name, false); err != nil {
			return err
		}
		started = true
		e.atEnd(migrationCopyID, "Migration "+name+" of this run is removed", r, migrationNS, resMigration, name)
		m, err := e.waitPhase(ctx, r, name, "AwaitingCutover", migrationCopyWait)
		if err != nil {
			return err
		}
		disks := migrationDisks(m)
		ev["disks"] = disks
		if len(disks) != 1 || disks[0]["claim"] == "" {
			return fmt.Errorf("the machine records %d disks, want one with its claim: %v", len(disks), disks)
		}
		claim = disks[0]["claim"]
		return nil
	}) {
		e.hashStep(ctx, f, rec, claim)
	}
	if started {
		checkStep(rec, migrationCopyID, 5, "the Migration of this check is canceled and no longer holds the machine", func(ev Evidence) error {
			ev["migration"] = name
			return e.freeMachine(ctx, r, name, ev)
		})
	}
	return nil
}

// freeMachine ends the Migration of the copy check when the check ends, not at
// the end of the run: MIG-G02, the next check of the manifest, migrates the
// same machine, and the controller gives a machine to one Migration at a time.
// It cancels the machine and waits until the Migration no longer holds it by
// the controller's rule: a Migration that is gone, ended, or whose machine has
// ended holds nothing.
func (e migrationEnv) freeMachine(ctx context.Context, r kube.Region, name string, ev Evidence) error {
	if _, err := e.run(ctx, r, "", migrationNS, "patch", resMigration, name, "--type", "merge", "-p", `{"spec": {"cancel": ["`+migrationVM+`"]}}`); err != nil {
		return fmt.Errorf("cancel Migration %s: %w", name, err)
	}
	return e.waitFor(ctx, migrationGoneWait, "Migration "+name+" frees machine "+migrationVM, func() (bool, string, error) {
		m, ok, err := e.get(ctx, r, migrationNS, resMigration, name)
		if err != nil {
			return false, "", err
		}
		if !ok {
			ev["state"] = "removed"
			return true, "removed", nil
		}
		phase, state := migrationPhase(m)
		ev["state"] = state
		if m.Str("metadata", "deletionTimestamp") != "" || migrationEnded(phase) {
			return true, state, nil
		}
		for _, vm := range m.Objects("status", "vms") {
			if vm.Str("id") == migrationVM && migrationEnded(vm.Str("phase")) {
				return true, state, nil
			}
		}
		return false, state, nil
	})
}

// migrationEnded says whether a phase of a Migration or of its machine is one
// the run cannot leave.
func migrationEnded(phase string) bool {
	switch phase {
	case "Accepted", "RolledBack", "Failed", "Canceled":
		return true
	}
	return false
}

// hashStep is step 4: the disk the copy wrote, read by a Job of the worker
// image.
func (e migrationEnv) hashStep(ctx context.Context, f *migrationFixture, rec StepRecorder, claim string) {
	r := f.region
	checkStep(rec, migrationCopyID, 4, "the written disk is raw and its SHA-256 is the sum of the source image unpacked to raw", func(ev Evidence) error {
		job := e.migrationName("copy-hash")
		ev["job"], ev["claim"] = job, claim
		doc, err := migrationHashJob(job, f.workerImage, claim)
		if err != nil {
			return err
		}
		if _, err := e.run(ctx, r, doc, "", "create", "-f", "-"); err != nil {
			return fmt.Errorf("create Job %s: %w", job, err)
		}
		e.atEnd(migrationCopyID, "Job "+job+" of this run is removed", r, migrationNS, "job", job)
		if err := e.waitJob(ctx, f, job); err != nil {
			return err
		}
		info, err := e.run(ctx, r, "", migrationNS, "logs", "job/"+job, "-c", "info")
		if err != nil {
			return err
		}
		var image struct {
			Format string `json:"format"`
			Size   int64  `json:"virtual-size"`
		}
		if err := json.Unmarshal(info, &image); err != nil {
			return fmt.Errorf("qemu-img info: %w: %s", err, info)
		}
		ev["format"], ev["virtual_size"] = image.Format, image.Size
		if image.Format != "raw" {
			return fmt.Errorf("the written disk is %q, want raw", image.Format)
		}
		sum, err := e.run(ctx, r, "", migrationNS, "logs", "job/"+job, "-c", "hash")
		if err != nil {
			return err
		}
		fields := strings.Fields(string(sum))
		if len(fields) == 0 {
			return errors.New("sha256sum printed nothing")
		}
		ev["sha256"], ev["want_sha256"] = fields[0], migrationRawSHA256
		if fields[0] != migrationRawSHA256 {
			return fmt.Errorf("the written disk has SHA-256 %s, the source unpacked to raw has %s", fields[0], migrationRawSHA256)
		}
		return nil
	})
}

// migrationDisks lists the disks the first machine of m records.
func migrationDisks(m kube.Object) []map[string]string {
	vms := m.Objects("status", "vms")
	if len(vms) == 0 {
		return nil
	}
	var out []map[string]string
	for _, d := range vms[0].Objects("disks") {
		out = append(out, map[string]string{"claim": d.Str("claim"), "volume": d.Str("volume"), "volumeId": d.Str("volumeId")})
	}
	return out
}

// waitJob waits for a Job to complete. A failed Job ends the wait with its
// condition.
func (e migrationEnv) waitJob(ctx context.Context, f *migrationFixture, job string) error {
	return e.waitFor(ctx, 10*time.Minute, "Job "+job+" Complete", func() (bool, string, error) {
		j, ok, err := e.get(ctx, f.region, migrationNS, "job", job)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "absent", nil
		}
		if failed, state := condition(j, "Failed"); failed {
			return false, state, errors.New(state)
		}
		done, state := condition(j, "Complete")
		return done, state, nil
	})
}

// migrationHashJob is a Job of the worker image that reads the format and the
// SHA-256 of the disk the copy wrote, with the claim mounted read-only, as a
// user that is not root and with no shell.
func migrationHashJob(name, image, claim string) (string, error) {
	container := func(n string, command ...string) map[string]any {
		return map[string]any{
			"name": n, "image": image, "command": command,
			"volumeMounts": []any{map[string]any{"name": "disk", "mountPath": "/target", "readOnly": true}},
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false, "privileged": false, "readOnlyRootFilesystem": true,
				"capabilities": map[string]any{"drop": []any{"ALL"}},
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "50m", "memory": "64Mi"},
				"limits":   map[string]any{"memory": "256Mi"},
			},
		}
	}
	job := map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": name, "namespace": migrationNS, "labels": map[string]any{"catalyst.openova.io/acceptance": "MIG-G01"}},
		"spec": map[string]any{
			"backoffLimit": 0, "activeDeadlineSeconds": 600,
			"template": map[string]any{"spec": map[string]any{
				"restartPolicy":                "Never",
				"automountServiceAccountToken": false,
				"securityContext": map[string]any{
					"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
					"seccompProfile": map[string]any{"type": "RuntimeDefault"},
				},
				"tolerations": []any{map[string]any{"key": migrationTaint, "operator": "Exists", "effect": "NoSchedule"}},
				"containers": []any{
					container("info", "qemu-img", "info", "--output=json", "/target/disk.img"),
					container("hash", "sha256sum", "/target/disk.img"),
				},
				"volumes": []any{map[string]any{"name": "disk", "persistentVolumeClaim": map[string]any{"claimName": claim, "readOnly": true}}},
			}},
		},
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
