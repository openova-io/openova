package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G14, Offline bundle: a Sovereign that reaches no origin registry
// takes a release from a bundle file (core/cmd/sovereign-ops/internal/bundle).
// In every region the check runs one Pod in flux-system, built from the pod
// template of the CronJob release-sync, so it has the image, the registry
// login and the trust of release-sync. Its three containers run in order:
//
//   - bundle-make writes the release the region runs (RELEASE_RUNNING_VERSION
//     of the ConfigMap sovereign-release) from the region's registry into a
//     bundle file, without the images of the capabilities that are off: the
//     region holds none of them, so --switched-on names the variables of the
//     ConfigMap sovereign-variables that are on, as release-sync does;
//   - bundle-load verifies with the same names that the bundle holds all of
//     that, signed by the release key, and loads it into the region's registry,
//     which already holds it, so no artifact changes and no channel tag moves;
//   - release-sync runs with ORIGIN_REGISTRY_HOST empty, so it reads only the
//     releases bundles loaded, and with RELEASE_AUTO false, so it moves no
//     channel tag.
//
// A region fails when its CronJob release-sync, its container release-sync or
// its running version cannot be read, when a container of the Pod ends with an
// exit code other than 0 (named with the end of its log), or when the log of
// release-sync does not show that it took the loaded release: it must say that
// the release the region runs, which an offline bundle loaded, is the release
// this Sovereign runs, and it must refuse nothing; a line of the origin or of
// another release does not count. A last step of each region deletes the Pod.
const offlineBundleID = "SOV-G14"

const (
	offlineBundleNamespace = "flux-system"
	offlineBundlePodName   = "sov-g14-offline-bundle"
	offlineBundleVariables = "sovereign-variables"
	// The login and the chain of the region's registry, as release-sync
	// mounts them (core/cmd/sovereign-ops/internal/releasesync/adapter.go).
	offlineBundleAuthFile  = "/var/run/release-sync/registry/config.json"
	offlineBundleChain     = "cutover-harbor-ca"
	offlineBundleChainFile = "/var/run/release-sync/registry-chain/ca.crt"
	// The bundle file lives on a volume of its own, and so does the TMPDIR of
	// bundle-make and bundle-load: each keeps the whole release there, and
	// needs room for twice the release the bundle volume holds, more than the
	// /tmp of the job template, which release-sync uses for one blob at a time.
	offlineBundleVolume    = "offline-bundle"
	offlineBundleDir       = "/var/run/offline-bundle"
	offlineBundleFile      = offlineBundleDir + "/release.tar"
	offlineBundleSize      = "16Gi"
	offlineBundleTmpVolume = "offline-bundle-tmp"
	offlineBundleTmpDir    = "/var/run/offline-bundle-tmp"
	offlineBundleTmpSize   = "32Gi"
)

type offlineBundleCheck struct {
	kubectl kubectlFunc
	wait    restoreWaits
}

func init() {
	RegisterCheck(offlineBundleCheck{kubectl: kube.Region.Run,
		wait: restoreWaits{ready: 45 * time.Minute, every: 10 * time.Second, gone: 5 * time.Minute}})
}

func (offlineBundleCheck) ID() string { return offlineBundleID }

func (c offlineBundleCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	n := 0
	for _, region := range cc.Regions {
		created := false
		n++
		checkStep(rec, offlineBundleID, n, "region "+region.ID+" loads the release it runs from a bundle file, and release-sync with no origin registry takes it",
			func(ev Evidence) error { return c.region(ctx, region, &created, ev) })
		if created {
			n++
			checkStep(rec, offlineBundleID, n, "the Pod "+offlineBundleNamespace+"/"+offlineBundlePodName+" of region "+region.ID+" is deleted",
				func(ev Evidence) error {
					ev["pod"] = offlineBundlePodName
					return c.deletePod(ctx, region)
				})
		}
	}
	return nil
}

// region runs the Pod of one region and judges what release-sync printed.
func (c offlineBundleCheck) region(ctx context.Context, region kube.Region, created *bool, ev Evidence) error {
	ev["region"], ev["pod"] = region.ID, offlineBundleNamespace+"/"+offlineBundlePodName
	job, err := c.object(ctx, region, "cronjob", platformUpgradeCronJob)
	if err != nil {
		return err
	}
	cm, err := c.object(ctx, region, "configmap", platformUpgradeConfigMap)
	if err != nil {
		return err
	}
	version := strings.TrimSpace(cm.Str("data", platformUpgradeVersion))
	if version == "" {
		return fmt.Errorf("the ConfigMap %s/%s has no %s: the release the region runs is not known", offlineBundleNamespace, platformUpgradeConfigMap, platformUpgradeVersion)
	}
	ev["version"] = version
	vars, err := c.object(ctx, region, "configmap", offlineBundleVariables)
	if err != nil {
		return err
	}
	on := offlineBundleSwitchedOn(vars)
	ev["switched_on"] = on
	ca, err := c.kubectl(region, ctx, nil, "-n", offlineBundleNamespace, "get", "secret", offlineBundleChain, "--ignore-not-found", "-o", `jsonpath={.data.ca\.crt}`)
	if err != nil {
		return fmt.Errorf("the chain %s of the region's registry cannot be read: %w", offlineBundleChain, err)
	}
	chain := strings.TrimSpace(string(ca)) != ""
	ev["chain"] = chain
	pod, err := offlineBundlePod(job, version, on, chain)
	if err != nil {
		return err
	}
	body, err := json.Marshal(pod)
	if err != nil {
		return err
	}
	if err := c.deletePod(ctx, region); err != nil {
		return fmt.Errorf("the Pod an earlier run left cannot be deleted: %w", err)
	}
	if _, err := c.kubectl(region, ctx, bytes.NewReader(body), "-n", offlineBundleNamespace, "create", "-f", "-"); err != nil {
		return fmt.Errorf("the Pod %s cannot be created: %w", offlineBundlePodName, err)
	}
	*created = true
	stopped, err := restoreWaitPod(ctx, c.kubectl, region, offlineBundleNamespace, offlineBundlePodName, "Succeeded", c.wait)
	if err != nil {
		return restoreWithLog(ctx, c.kubectl, region, offlineBundleNamespace, offlineBundlePodName, stopped, err)
	}
	out, err := c.kubectl(region, ctx, nil, "-n", offlineBundleNamespace, "logs", offlineBundlePodName, "-c", platformUpgradeCronJob)
	if err != nil {
		return fmt.Errorf("the log of release-sync cannot be read: %w", err)
	}
	lines := offlineBundleLines(out)
	ev["release_sync"] = lines
	return offlineBundleJudge(lines, version)
}

// object reads one object of flux-system.
func (c offlineBundleCheck) object(ctx context.Context, region kube.Region, kind, name string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", offlineBundleNamespace, "get", kind, name, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("the %s %s/%s cannot be read: %w", kind, offlineBundleNamespace, name, err)
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("the %s %s/%s is not JSON: %v", kind, offlineBundleNamespace, name, err)
	}
	return o, nil
}

// deletePod deletes the Pod of the check and waits until it is gone.
func (c offlineBundleCheck) deletePod(ctx context.Context, region kube.Region) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait.gone+time.Minute)
	defer cancel()
	_, err := c.kubectl(region, cleanup, nil, "-n", offlineBundleNamespace, "delete", "pod", offlineBundlePodName, "--ignore-not-found", "--timeout="+c.wait.gone.String())
	return err
}

// offlineBundlePod is the Pod of the check: the pod template of the CronJob
// job, its container release-sync run three times. $(LOCAL_REGISTRY_HOST) and
// $(REGISTRY_PATH_RELEASE) are expanded by the kubelet from the environment
// release-sync has. on are the variables that are switched on, by name.
func offlineBundlePod(job kube.Object, version, on string, chain bool) (map[string]any, error) {
	raw, err := json.Marshal(job.Get("spec", "jobTemplate", "spec", "template"))
	if err != nil {
		return nil, err
	}
	var tmpl map[string]any
	if err := json.Unmarshal(raw, &tmpl); err != nil || tmpl == nil {
		return nil, fmt.Errorf("the CronJob %s/%s has no pod template", offlineBundleNamespace, platformUpgradeCronJob)
	}
	spec, _ := tmpl["spec"].(map[string]any)
	var main map[string]any
	for _, c := range kube.Object(spec).Objects("containers") {
		if c.Str("name") == platformUpgradeCronJob {
			main = c
		}
	}
	if main == nil {
		return nil, fmt.Errorf("the CronJob %s/%s has no container %s", offlineBundleNamespace, platformUpgradeCronJob, platformUpgradeCronJob)
	}
	ca := func(flag string) []any {
		if chain {
			return []any{flag, offlineBundleChainFile}
		}
		return nil
	}
	common := []any{"--auth-file", offlineBundleAuthFile, "--version", version, "--release-path", "$(REGISTRY_PATH_RELEASE)", "--switched-on", on}
	mk := offlineBundleContainer(main, "bundle-make", append(append(append([]any{"bundle-make", "--from", "$(LOCAL_REGISTRY_HOST)"}, ca("--from-ca")...),
		common...), "--output", offlineBundleFile))
	load := offlineBundleContainer(main, "bundle-load", append(append([]any{"bundle-load", "--input", offlineBundleFile, "--to", "$(LOCAL_REGISTRY_HOST)"},
		ca("--to-ca")...), common...))
	run := map[string]any{}
	for k, v := range main {
		run[k] = v
	}
	run["env"] = offlineBundleEnv(main["env"], map[string]string{"ORIGIN_REGISTRY_HOST": "", "RELEASE_AUTO": "false"})
	inits, _ := spec["initContainers"].([]any)
	spec["initContainers"] = append(inits, mk, load)
	spec["containers"] = []any{run}
	spec["restartPolicy"] = "Never"
	vols, _ := spec["volumes"].([]any)
	spec["volumes"] = append(vols, map[string]any{"name": offlineBundleVolume, "emptyDir": map[string]any{"sizeLimit": offlineBundleSize}},
		map[string]any{"name": offlineBundleTmpVolume, "emptyDir": map[string]any{"sizeLimit": offlineBundleTmpSize}})
	meta, _ := tmpl["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["name"], meta["namespace"] = offlineBundlePodName, offlineBundleNamespace
	return map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": spec}, nil
}

// offlineBundleSwitchedOn are the names of the variables of the ConfigMap vars
// that are neither empty nor false, sorted and joined by commas: the rule of
// release.SwitchedOn, by which release-sync names them. No value is returned.
func offlineBundleSwitchedOn(vars kube.Object) string {
	data, _ := vars.Get("data").(map[string]any)
	var on []string
	for name := range data {
		if v := vars.Str("data", name); v != "" && !strings.EqualFold(v, "false") {
			on = append(on, name)
		}
	}
	slices.Sort(on)
	return strings.Join(on, ",")
}

// offlineBundleContainer is a copy of the container release-sync under name,
// run with args, that mounts the volume of the bundle file and keeps its
// TMPDIR on the volume of its own.
func offlineBundleContainer(main map[string]any, name string, args []any) map[string]any {
	c := map[string]any{}
	for k, v := range main {
		c[k] = v
	}
	delete(c, "command")
	c["name"], c["args"] = name, args
	c["env"] = offlineBundleEnv(main["env"], map[string]string{"TMPDIR": offlineBundleTmpDir})
	mounts, _ := main["volumeMounts"].([]any)
	c["volumeMounts"] = append(append([]any{}, mounts...), map[string]any{"name": offlineBundleVolume, "mountPath": offlineBundleDir},
		map[string]any{"name": offlineBundleTmpVolume, "mountPath": offlineBundleTmpDir})
	return c
}

// offlineBundleEnv is env with each variable of set at its value: a variable
// of env is replaced, the others are added in the order of their names. A
// variable env names wins over the one envFrom gives.
func offlineBundleEnv(env any, set map[string]string) []any {
	list, _ := env.([]any)
	out := []any{}
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			if _, replaced := set[kube.Object(m).Str("name")]; replaced {
				continue
			}
		}
		out = append(out, e)
	}
	for _, k := range slices.Sorted(maps.Keys(set)) {
		out = append(out, map[string]any{"name": k, "value": set[k]})
	}
	return out
}

// offlineBundleLines are the non-empty lines of a log.
func offlineBundleLines(out []byte) []string {
	lines := []string{}
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// offlineBundleJudge passes when release-sync took the loaded release: a line
// says that the release version, which an offline bundle loaded, is the
// release this Sovereign runs, and no line refuses. A line of the origin, of
// no bundle loaded or of another release does not pass.
func offlineBundleJudge(lines []string, version string) error {
	took := false
	for _, l := range lines {
		if strings.Contains(l, "release-sync: refused:") {
			return fmt.Errorf("release-sync with no origin registry refused the loaded release: %s", l)
		}
		if strings.Contains(l, "nothing to do: the release "+version+" of the channel ") &&
			strings.HasSuffix(l, ", which an offline bundle loaded, is the release this Sovereign runs") {
			took = true
		}
	}
	if !took {
		return fmt.Errorf("release-sync with no origin registry did not take the release %s a bundle loaded; its log: %s", version, strings.Join(lines, " | "))
	}
	return nil
}
