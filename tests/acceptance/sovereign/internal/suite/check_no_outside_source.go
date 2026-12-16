package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G03, No outside source: once a region consumes its own registry
// (SOVEREIGN_CONSUME=local), a node pulls from that registry and from nothing
// else. In every region it asserts three clauses:
//
//  1. A pull of noOutsideImage, whose registry name is no entry of the
//     registry file (no key of REGISTRY_PROXY_PROJECTS_JSON and not
//     LOCAL_REGISTRY_HOST of flux-system/sovereign-variables), fails: a Pod of
//     that image in a namespace of its own (no-outside-pull-<run>) waits with
//     ErrImagePull or ImagePullBackOff within settle. A Pod that runs pulled
//     the image from outside the Sovereign. The namespace is deleted after.
//  2. A closure image pulls fresh on every node: the node probe (sec_probe.go,
//     namespace no-outside-<run>, one Pod per node) runs secProbeImage with
//     imagePullPolicy Always, so its Pod is Ready only after the node pulled
//     the image again.
//  3. The registry file /etc/rancher/k3s/registries.yaml of every node, read
//     by that probe, lists for every name exactly one endpoint,
//     https://<LOCAL_REGISTRY_HOST>, and has the entry "*", so that a name it
//     does not list goes to that registry too. Only its mirrors are recorded,
//     never its configs, which hold a login.
//
// A ConfigMap, key or file the check cannot read fails the step that needs
// it; an absent value is never read as a pass.
const noOutsideID = "SOV-G03"

// noOutsideImage is a public image of mcr.microsoft.com, a registry that no
// proxy project of Harbor carries (the proxy list of
// platform/harbor/chart/values.yaml names it nowhere): with the default
// endpoint disabled and "*" on the region's registry, its pull goes to that
// registry, which holds no project of that path, and fails.
const noOutsideImage, noOutsideName = "mcr.microsoft.com/cbl-mariner/busybox:2.0", "mcr.microsoft.com"

// noOutsidePod is the probe Pod that pulls its image again on every start.
var noOutsidePod = strings.Replace(secProbePod, `"image": %q,`, `"image": %q, "imagePullPolicy": "Always",`, 1)

// noOutsidePullPod is the Pod of clause 1 as JSON: its namespace and image.
const noOutsidePullPod = `{"apiVersion": "v1", "kind": "Pod",
  "metadata": {"name": "outside", "namespace": %q, "labels": {"app.kubernetes.io/name": "no-outside-pull"}},
  "spec": {"restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
    "automountServiceAccountToken": false, "enableServiceLinks": false, "tolerations": [{"operator": "Exists"}],
    "containers": [{"name": "outside", "image": %q, "imagePullPolicy": "Always", "command": ["sleep", "60"],
      "securityContext": {"runAsUser": 65534, "runAsNonRoot": true, "allowPrivilegeEscalation": false,
        "readOnlyRootFilesystem": true, "capabilities": {"drop": ["ALL"]}},
      "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"memory": "32Mi"}}}]}}`

// noOutsideSettle and noOutsideEvery bound the wait of clause 1: kubelet
// reports a failed pull within its first try, and backs off after it.
const noOutsideSettle, noOutsideEvery = 3 * time.Minute, 5 * time.Second

// noOutsideCheck is check SOV-G03. vars reads flux-system/sovereign-variables of
// a region (bornLocalVariables); settle and every bound the wait of clause 1.
type noOutsideCheck struct {
	kubectl       kubectlFunc
	vars          func(context.Context, kube.Region) (map[string]string, error)
	settle, every time.Duration
}

func init() {
	RegisterCheck(noOutsideCheck{kubectl: kube.Region.Run, vars: bornLocalVariables, settle: noOutsideSettle, every: noOutsideEvery})
}

func (noOutsideCheck) ID() string { return noOutsideID }

// Run fails with no region in secProbe.run: no region gives no step.
func (c noOutsideCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	n := 0
	for _, region := range cc.Regions {
		n++
		checkStep(rec, noOutsideID, n, "a pull of "+noOutsideImage+", a name outside the registry file, fails in region "+region.ID, func(ev Evidence) error {
			return c.outsidePull(ctx, region, ev)
		})
	}
	return secProbe{id: noOutsideID, prefix: "no-outside", mode: "born-local", pod: noOutsidePod, script: bornLocalScript, selector: "kubernetes.io/hostname",
		first: n, kubectl: c.kubectl, what: "the closure image pulled fresh and the registry file lists the region's own registry as the one endpoint of every name",
		setup: func(ctx context.Context, region kube.Region, _ string) ([]string, error) {
			vars, err := c.vars(ctx, region)
			if err == nil && vars["LOCAL_REGISTRY_HOST"] == "" {
				err = fmt.Errorf("sovereign-variables of region %s has no LOCAL_REGISTRY_HOST", region.ID)
			}
			return []string{vars["LOCAL_REGISTRY_HOST"]}, err
		},
		judge: judgeNoOutsideRegistry}.run(ctx, cc, rec)
}

// outsidePull is clause 1 in one region.
func (c noOutsideCheck) outsidePull(ctx context.Context, region kube.Region, ev Evidence) (err error) {
	vars, err := c.vars(ctx, region)
	if err != nil {
		return err
	}
	var projects map[string]string
	if json.Unmarshal([]byte(vars["REGISTRY_PROXY_PROJECTS_JSON"]), &projects) != nil || len(projects) == 0 {
		return fmt.Errorf("sovereign-variables of region %s has no REGISTRY_PROXY_PROJECTS_JSON to tell the names of the registry file", region.ID)
	}
	if _, listed := projects[noOutsideName]; listed || vars["LOCAL_REGISTRY_HOST"] == noOutsideName {
		return fmt.Errorf("region %s lists %s in its registry file, so its pull tests no name outside it", region.ID, noOutsideName)
	}
	ns := "no-outside-pull-" + strings.ToLower(NewRunID(time.Now()))
	ev["namespace"], ev["image"] = ns, noOutsideImage
	if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, derr := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
		err = errors.Join(err, derr)
	}()
	if _, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(noOutsidePullPod, ns, noOutsideImage)), "-n", ns, "create", "-f", "-"); err != nil {
		return err
	}
	last, err := poll(ctx, c.settle, c.every, func() (bool, string, error) {
		out, err := c.kubectl(region, ctx, nil, "-n", ns, "get", "pod", "outside", "-o", "jsonpath={.status.phase} {.status.containerStatuses[0].state.waiting.reason}")
		if err != nil {
			return false, "", err
		}
		f := strings.Fields(string(out))
		switch {
		case len(f) > 1 && (f[1] == "ErrImagePull" || f[1] == "ImagePullBackOff"):
			return true, strings.Join(f, " "), nil
		case len(f) > 0 && (f[0] == "Running" || f[0] == "Succeeded" || f[0] == "Failed"):
			return false, strings.Join(f, " "), fmt.Errorf("region %s pulled %s, a name outside its registry file: a node reached a registry outside the Sovereign", region.ID, noOutsideImage)
		}
		return false, strings.Join(f, " "), nil
	})
	ev["observed"] = last
	return err
}

// judgeNoOutsideRegistry judges what the probe printed in the mode born-local:
// every name of the registry file has the one endpoint https://<own>.
func judgeNoOutsideRegistry(v probeValues, ev Evidence) error {
	own := "https://" + v.one("own")
	ev["own_registry"] = own
	switch raw := v["registries"]; {
	case len(raw) == 0:
		return errors.New("the probe did not finish")
	case raw[len(raw)-1] == "unreadable":
		return errors.New("the node has no readable /etc/rancher/k3s/registries.yaml")
	}
	b, err := base64.StdEncoding.DecodeString(v.one("registries"))
	if err != nil {
		return errors.New("the probe printed the registry file in no base64")
	}
	var file struct {
		Mirrors map[string]struct {
			Endpoint []string `json:"endpoint"`
		} `json:"mirrors"`
	}
	tree, err := bornLocalYAML(b)
	if err == nil {
		j, _ := json.Marshal(tree)
		if json.Unmarshal(j, &file) != nil {
			err = errors.New("its mirrors are not names that each hold a list of endpoints")
		}
	}
	if err != nil {
		return fmt.Errorf("/etc/rancher/k3s/registries.yaml is not YAML this check reads: %w", err)
	}
	mirrors, other := map[string][]string{}, []string{}
	for name, m := range file.Mirrors {
		mirrors[name] = m.Endpoint
		if len(m.Endpoint) != 1 || m.Endpoint[0] != own {
			other = append(other, name)
		}
	}
	sort.Strings(other)
	ev["mirrors"] = mirrors
	faults := []string{}
	if len(mirrors) == 0 {
		faults = append(faults, "the registry file lists no name")
	} else if _, ok := file.Mirrors["*"]; !ok {
		faults = append(faults, `the registry file has no entry "*", so a name it does not list is not held to the region's own registry`)
	}
	if len(other) > 0 {
		faults = append(faults, fmt.Sprintf("the one endpoint is not %s for [%s]", own, strings.Join(other, " ")))
	}
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}
