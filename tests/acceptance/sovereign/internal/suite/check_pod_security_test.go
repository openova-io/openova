package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g07Cluster answers kubectl for check CMP-G07: the namespace of the test
// Organization in region-a, labelled baseline, and a Pod Security admission
// that refuses a privileged Pod at the namespace's level; defect names what
// the cluster does wrong.
type g07Cluster struct {
	t      *testing.T
	defect string
	calls  []string
	pods   map[string]string // the Pods created: name to JSON
}

// g07Namespace is the namespace as read in a region, or "" where the region
// does not have it.
func (f *g07Cluster) namespace(region string) string {
	home, labels := "region-a", map[string]string{podSecurityEnforce: "baseline", podSecurityVersion: "latest"}
	switch f.defect {
	case "the labels are missing":
		labels = nil
	case "the level is privileged":
		labels[podSecurityEnforce] = "privileged"
	case "the level is restricted":
		labels[podSecurityEnforce] = "restricted"
	case "the namespace is in the second region":
		home = "region-b"
	case "no region has the namespace":
		home = ""
	case "the second region lacks the labels":
		if region == "region-b" {
			return `{"metadata":{"name":"gate-cmp-g07","labels":{"openova.io/organization":"gate-cmp-g07"}}}`
		}
	}
	if region != home {
		return ""
	}
	labels = mergeLabels(labels, map[string]string{"openova.io/organization": podSecurityOrg})
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": podSecurityOrg, "labels": labels}})
	return string(b)
}

func mergeLabels(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range []map[string]string{a, b} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func (f *g07Cluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, r.ID+": "+cmd)
	switch {
	case cmd == "get namespace "+podSecurityOrg+" --ignore-not-found -o json":
		if f.defect == "the namespace is unread" {
			return nil, errors.New("error: You must be logged in to the server (Unauthorized)")
		}
		return []byte(f.namespace(r.ID)), nil
	case cmd == "create -f -":
		b, err := io.ReadAll(stdin)
		if err != nil {
			f.t.Fatal(err)
		}
		var pod struct {
			Metadata struct{ Name, Namespace string }
		}
		if err := json.Unmarshal(b, &pod); err != nil || pod.Metadata.Namespace != podSecurityOrg {
			f.t.Fatalf("the check created a Pod that is not JSON or not in %s: %v %s", podSecurityOrg, err, b)
		}
		f.pods[pod.Metadata.Name] = string(b)
		level := "baseline"
		if f.defect == "the level is restricted" {
			level = "restricted"
		}
		privileged := strings.Contains(string(b), `"privileged":true`)
		switch {
		case privileged && f.defect == "the privileged pod is admitted":
			return []byte("pod/" + pod.Metadata.Name + " created"), nil
		case privileged && f.defect == "a webhook refuses the privileged pod":
			return nil, errors.New(`Error from server: error when creating "STDIN": admission webhook "validate.kyverno.svc-fail" denied the request: privileged containers are not allowed`)
		case privileged || f.defect == "the csi pod is refused":
			return nil, errors.New(`Error from server (Forbidden): error when creating "STDIN": pods "` + pod.Metadata.Name + `" is forbidden: violates PodSecurity "` + level + `:latest": privileged (container "main" must not set securityContext.privileged=true)`)
		}
		return []byte("pod/" + pod.Metadata.Name + " created"), nil
	case strings.HasPrefix(cmd, "-n "+podSecurityOrg+" delete pod cmp-g07-privileged-"):
		return nil, nil
	}
	f.t.Errorf("unexpected kubectl %s", cmd)
	return nil, errors.New("unexpected kubectl " + cmd)
}

func TestPodSecurityCheck(t *testing.T) {
	if c, ok := registry[podSecurityID].(podSecurityCheck); !ok || c.kubectl == nil || c.ensure == nil || podSecurityID != "CMP-G07" {
		t.Fatalf("check %s is not registered with its kubectl and its way to the Organization", podSecurityID)
	}
	for _, c := range []struct {
		defect, want, region string
	}{
		{"", "", "region-a"},
		{"the level is restricted", "", "region-a"},
		{"the namespace is in the second region", "", "region-b"},
		{"no Organization", "CMP-G07.1: the Organization gate-cmp-g07 is not done", ""},
		{"the labels are missing", `CMP-G07.1: region-a: the namespace gate-cmp-g07 has pod-security.kubernetes.io/enforce="", not baseline or restricted`, ""},
		{"the level is privileged", `CMP-G07.1: region-a: the namespace gate-cmp-g07 has pod-security.kubernetes.io/enforce="privileged"`, ""},
		{"the second region lacks the labels", `CMP-G07.1: region-b: the namespace gate-cmp-g07 has pod-security.kubernetes.io/enforce=""`, ""},
		{"no region has the namespace", "CMP-G07.1: no region has the namespace gate-cmp-g07 of the Organization", ""},
		{"the namespace is unread", "CMP-G07.1: region-a: read the namespace gate-cmp-g07: error: You must be logged in", ""},
		{"the privileged pod is admitted", "CMP-G07.2: the privileged Pod was admitted", "region-a"},
		{"a webhook refuses the privileged pod", `CMP-G07.2: the privileged Pod was refused, but not by Pod Security admission with "violates PodSecurity \"baseline:"`, "region-a"},
		{"the csi pod is refused", "CMP-G07.3: the Pod with a CSI volume was refused: Error from server (Forbidden)", "region-a"},
	} {
		f := &g07Cluster{t: t, defect: c.defect, pods: map[string]string{}}
		ensure := func(_ context.Context, _ *CheckContext, slug string) error {
			if slug != podSecurityOrg {
				t.Errorf("the check made the Organization %q, not %s", slug, podSecurityOrg)
			}
			if c.defect == "no Organization" {
				return errors.New("the Organization gate-cmp-g07 is not done: state provisioning")
			}
			return nil
		}
		r := runCheck(t, "none", podSecurityCheck{kubectl: f.kubectl, ensure: ensure}, &CheckContext{})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		switch {
		case c.want == "" && (got.Status != Pass || len(r.run.Steps) != 3):
			t.Errorf("%q: want PASS with 3 steps, got %s with %d steps: %v", c.defect, got.Status, len(r.run.Steps), failed)
		case c.want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, c.want) })):
			t.Errorf("%s: want a failed step %q, got %s: %v", c.defect, c.want, got.Status, failed)
		}
		if c.region == "" {
			// Step 1 failed: no Pod is created, and steps 2 and 3 say why.
			if len(f.pods) != 0 || len(r.run.Steps) != 3 || r.run.Steps[1].Status != Skip || r.run.Steps[2].Status != Skip {
				t.Errorf("%s: a Pod was created, or steps 2 and 3 are not skipped: %v %s", c.defect, f.pods, calls)
			}
			continue
		}
		var created, deleted []string
		for _, call := range f.calls {
			switch {
			case strings.HasSuffix(call, ": create -f -"):
				created = append(created, call)
			case strings.Contains(call, " delete pod "):
				deleted = append(deleted, call)
			}
		}
		names := []string{}
		for name := range f.pods {
			names = append(names, name)
		}
		slices.Sort(names)
		if len(names) != 2 || !strings.HasPrefix(names[0], "cmp-g07-csi-") || !strings.HasPrefix(names[1], "cmp-g07-privileged-") ||
			len(created) != 2 || !strings.HasPrefix(created[0], c.region+": ") || !strings.HasPrefix(created[1], c.region+": ") {
			t.Errorf("%s: want the privileged and the CSI Pod created in %s, got %v %v", c.defect, c.region, names, created)
			continue
		}
		want := c.region + ": -n gate-cmp-g07 delete pod " + names[1] + " " + names[0] + " --wait=false --ignore-not-found"
		if len(deleted) != 1 || deleted[0] != want {
			t.Errorf("%s: the Pods of the check are not deleted at the end: want %q, got %v", c.defect, want, deleted)
		}
		if c.defect != "" {
			continue
		}
		privileged, csi := f.pods[names[1]], f.pods[names[0]]
		for _, p := range []string{privileged, csi} {
			if !strings.Contains(p, `"automountServiceAccountToken":false`) || !strings.Contains(p, `"image":"`+secProbeImage+`"`) {
				t.Errorf("a Pod of the check mounts a token or is not of the probe image: %s", p)
			}
		}
		if strings.Contains(privileged, "allowPrivilegeEscalation") || strings.Contains(privileged, "volumes") {
			t.Errorf("the privileged Pod sets a field that validation refuses with privileged, or a volume: %s", privileged)
		}
		for _, part := range []string{`"driver":"` + podSecurityCSI + `"`, `"readOnly":true`, `"allowPrivilegeEscalation":false`, `"drop":["ALL"]`, `"mountPath":"/var/run/secrets/openova"`} {
			if !strings.Contains(csi, part) || strings.Contains(csi, `"privileged"`) {
				t.Errorf("the CSI Pod lacks %q or is privileged: %s", part, csi)
			}
		}
	}
}
