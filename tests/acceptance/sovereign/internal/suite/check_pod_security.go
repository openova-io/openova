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

// Check CMP-G07, the pod security level of an Organization host namespace
// (CMP-068). The Organization controller labels the namespace of every
// Organization so that the API server's built-in Pod Security admission
// enforces the level baseline. The check makes the test Organization
// gate-cmp-g07 through the console API and, in its host namespace:
//
//  1. reads the namespace in every region that has it: each enforces
//     baseline or restricted;
//  2. creates a privileged Pod, which Pod Security admission refuses at that
//     level (an admitted Pod, or a refusal by a webhook or a policy, fails);
//  3. creates a Pod with an inline CSI volume of the Secrets Store driver and
//     no service-account token, which is admitted.
//
// The Pods are created for real, never with a dry run, and deleted at the
// end; whether one runs does not matter, only its admission. When step 1
// fails no Pod is created, as a privileged one might then run.
const (
	podSecurityID  = "CMP-G07"
	podSecurityOrg = "gate-cmp-g07"

	podSecurityEnforce = "pod-security.kubernetes.io/enforce"
	podSecurityVersion = "pod-security.kubernetes.io/enforce-version"
	podSecurityCSI     = "secrets-store.csi.k8s.io"
)

type podSecurityCheck struct {
	kubectl kubectlFunc
	// ensure makes the test Organization through the console API and waits
	// until it is done (EnsureOrganization).
	ensure func(ctx context.Context, cc *CheckContext, slug string) error
}

func init() {
	RegisterCheck(podSecurityCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization})
}

func (podSecurityCheck) ID() string { return podSecurityID }

func (c podSecurityCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	run := strings.ToLower(NewRunID(time.Now()))
	ns, suffix := podSecurityOrg, run[len(run)-10:]
	privileged, csi := "cmp-g07-privileged-"+suffix, "cmp-g07-csi-"+suffix
	var region kube.Region
	level := ""
	labelled := checkStep(rec, podSecurityID, 1, "the host namespace of the test Organization enforces the pod security level baseline or restricted in every region that has it", func(ev Evidence) error {
		if err := c.ensure(ctx, cc, podSecurityOrg); err != nil {
			return err
		}
		found := map[string]any{}
		for _, r := range cc.Regions {
			out, err := c.kubectl(r, ctx, nil, "get", "namespace", ns, "--ignore-not-found", "-o", "json")
			if err != nil {
				return fmt.Errorf("%s: read the namespace %s: %s", r.ID, ns, lastLine(err.Error()))
			}
			if strings.TrimSpace(string(out)) == "" {
				continue
			}
			var obj struct {
				Metadata struct {
					Labels map[string]string `json:"labels"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(out, &obj); err != nil {
				return fmt.Errorf("%s: the namespace %s is not JSON: %v", r.ID, ns, err)
			}
			got := obj.Metadata.Labels[podSecurityEnforce]
			found[r.ID] = map[string]string{podSecurityEnforce: got, podSecurityVersion: obj.Metadata.Labels[podSecurityVersion]}
			if got != "baseline" && got != "restricted" {
				ev["namespaces"] = found
				return fmt.Errorf("%s: the namespace %s has %s=%q, not baseline or restricted", r.ID, ns, podSecurityEnforce, got)
			}
			if level == "" {
				region, level = r, got
			}
		}
		ev["namespaces"] = found
		if level == "" {
			return fmt.Errorf("no region has the namespace %s of the Organization", ns)
		}
		return nil
	})
	privilegedStep := "a privileged Pod in the namespace is refused by Pod Security admission"
	csiStep := "a Pod with an inline CSI volume of the driver " + podSecurityCSI + " and no service-account token is admitted in the namespace"
	if !labelled {
		reason := "step 1 failed, so no Pod is created"
		rec.Skip(podSecurityID+".2", privilegedStep, reason)
		rec.Skip(podSecurityID+".3", csiStep, reason)
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		_, _ = c.kubectl(region, cleanup, nil, "-n", ns, "delete", "pod", privileged, csi, "--wait=false", "--ignore-not-found")
	}()
	checkStep(rec, podSecurityID, 2, privilegedStep, func(ev Evidence) error {
		ev["region"] = region.ID
		_, err := c.kubectl(region, ctx, strings.NewReader(podSecurityPod(privileged, ns, true, nil)), "create", "-f", "-")
		if err == nil {
			return errors.New("the privileged Pod was admitted")
		}
		ev["refusal"] = lastLine(err.Error())
		if says := `violates PodSecurity "` + level + ":"; !strings.Contains(err.Error(), says) {
			return fmt.Errorf("the privileged Pod was refused, but not by Pod Security admission with %q: %s", says, lastLine(err.Error()))
		}
		return nil
	})
	checkStep(rec, podSecurityID, 3, csiStep, func(ev Evidence) error {
		ev["region"] = region.ID
		volumes := []any{map[string]any{"name": "secrets", "csi": map[string]any{"driver": podSecurityCSI, "readOnly": true,
			"volumeAttributes": map[string]any{"secretProviderClass": "cmp-g07"}}}}
		if _, err := c.kubectl(region, ctx, strings.NewReader(podSecurityPod(csi, ns, false, volumes)), "create", "-f", "-"); err != nil {
			return fmt.Errorf("the Pod with a CSI volume was refused: %s", lastLine(err.Error()))
		}
		return nil
	})
	return nil
}

// podSecurityPod is a Pod of the probe image as JSON, without a
// service-account token. A plain one meets the level restricted; a privileged
// one sets securityContext.privileged and nothing that field validation
// would refuse before admission judges it.
func podSecurityPod(name, ns string, privileged bool, volumes []any) string {
	security := map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	if privileged {
		security = map[string]any{"privileged": true}
	}
	container := map[string]any{"name": "main", "image": secProbeImage, "command": []string{"sleep", "600"},
		"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}, "limits": map[string]any{"memory": "64Mi"}},
		"securityContext": security}
	spec := map[string]any{"automountServiceAccountToken": false, "restartPolicy": "Never",
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 10001, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers":      []any{container}}
	if volumes != nil {
		spec["volumes"] = volumes
		container["volumeMounts"] = []any{map[string]any{"name": "secrets", "mountPath": "/var/run/secrets/openova", "readOnly": true}}
	}
	b, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": name, "namespace": ns}, "spec": spec})
	return string(b)
}
