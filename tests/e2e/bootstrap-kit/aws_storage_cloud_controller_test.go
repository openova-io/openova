package bootstrapkit

// The storage driver and the cloud controller of the third cloud (AWS): the
// render of each Blueprint holds what a region of that cloud needs and
// nothing a front door must never get. Slots 55d (bp-aws-ebs-csi) and 55e
// (bp-aws-cloud-controller) are listed by the AWS overlay only; that is held
// by provider_pack_cld144_test.go.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// awsChart is one of the two Blueprints, with the upstream chart it wraps.
type awsChart struct {
	dir      string
	release  string
	upstream string
}

var awsCharts = []awsChart{
	{dir: "platform/aws-ebs-csi/chart", release: "aws-ebs-csi", upstream: "aws-ebs-csi-driver-2.69.1.tgz"},
	{dir: "platform/aws-cloud-controller/chart", release: "aws-cloud-controller", upstream: "aws-cloud-controller-manager-0.0.12.tgz"},
}

// awsRender renders one Blueprint with the values its slot sets (enabled).
func awsRender(t *testing.T, c awsChart) []map[string]any {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	dir := filepath.Join(repoRoot(t), c.dir)
	ensureChartDeps(t, helmBin, dir)
	docs, err := n184Render(helmBin, dir, c.release, "kube-system", filepath.Join(dir, "ci", "nodeport-render-values.yaml"))
	if err != nil {
		t.Fatalf("%s: helm template: %v", c.dir, err)
	}
	if len(docs) == 0 {
		t.Fatalf("%s: the enabled render is empty", c.dir)
	}
	return docs
}

// awsContainers returns every container and init container of every
// workload of a render.
func awsContainers(docs []map[string]any) []map[string]any {
	var out []map[string]any
	for _, d := range docs {
		switch d["kind"] {
		case "DaemonSet", "Deployment", "StatefulSet", "Job":
		default:
			continue
		}
		spec, _ := d["spec"].(map[string]any)
		tpl, _ := spec["template"].(map[string]any)
		pod, _ := tpl["spec"].(map[string]any)
		for _, key := range []string{"initContainers", "containers"} {
			list, _ := pod[key].([]any)
			for _, c := range list {
				if m, ok := c.(map[string]any); ok {
					out = append(out, m)
				}
			}
		}
	}
	return out
}

// TestAwsBlueprintsUpstreamByDigestImagesByDigestNoFrontDoor holds, for both
// Blueprints: the upstream chart archive is the one whose digest the values
// pin, every image is by digest, and no Service of type NodePort or
// LoadBalancer is rendered.
func TestAwsBlueprintsUpstreamByDigestImagesByDigestNoFrontDoor(t *testing.T) {
	for _, c := range awsCharts {
		docs := awsRender(t, c)
		dir := filepath.Join(repoRoot(t), c.dir)
		archive, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "charts", c.upstream)))
		if err != nil {
			t.Fatalf("%s: the upstream chart archive: %v", c.dir, err)
		}
		sum := sha256.Sum256(archive)
		values, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "values.yaml")))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(values), "sha256:"+hex.EncodeToString(sum[:])) {
			t.Errorf("%s: values.yaml does not pin the digest of %s (sha256:%s)", c.dir, c.upstream, hex.EncodeToString(sum[:]))
		}
		containers := awsContainers(docs)
		if len(containers) == 0 {
			t.Errorf("%s: the render has no container", c.dir)
		}
		for _, ct := range containers {
			image, _ := ct["image"].(string)
			if !strings.Contains(image, "@sha256:") {
				t.Errorf("%s: container %v has image %q, not by digest", c.dir, ct["name"], image)
			}
		}
		for _, d := range docs {
			if d["kind"] != "Service" {
				continue
			}
			spec, _ := d["spec"].(map[string]any)
			if typ, _ := spec["type"].(string); typ == "NodePort" || typ == "LoadBalancer" {
				meta, _ := d["metadata"].(map[string]any)
				t.Errorf("%s: Service %v is of type %s", c.dir, meta["name"], typ)
			}
		}
	}
}

// TestAwsEbsCsiDefaultClassEncryptedWaitsForConsumer holds the storage class
// the slot asks for: the one default class, gp3, encrypted, bound only when
// the first consumer is scheduled.
func TestAwsEbsCsiDefaultClassEncryptedWaitsForConsumer(t *testing.T) {
	docs := awsRender(t, awsCharts[0])
	defaults := 0
	for _, d := range docs {
		if d["kind"] != "StorageClass" {
			continue
		}
		meta, _ := d["metadata"].(map[string]any)
		ann, _ := meta["annotations"].(map[string]any)
		if ann["storageclass.kubernetes.io/is-default-class"] != "true" {
			continue
		}
		defaults++
		params, _ := d["parameters"].(map[string]any)
		if d["provisioner"] != "ebs.csi.aws.com" {
			t.Errorf("default class %v: provisioner %v, want ebs.csi.aws.com", meta["name"], d["provisioner"])
		}
		if params["type"] != "gp3" || params["encrypted"] != "true" {
			t.Errorf("default class %v: parameters %v, want type gp3 and encrypted \"true\"", meta["name"], params)
		}
		if d["volumeBindingMode"] != "WaitForFirstConsumer" {
			t.Errorf("default class %v: volumeBindingMode %v, want WaitForFirstConsumer", meta["name"], d["volumeBindingMode"])
		}
	}
	if defaults != 1 {
		t.Errorf("the render holds %d default storage classes, want exactly 1", defaults)
	}
	for _, ct := range awsContainers(docs) {
		for _, a := range asSlice(ct["args"]) {
			if s, _ := a.(string); strings.HasPrefix(s, "--extra-tags") {
				t.Errorf("container %v tags the volumes it creates (%s)", ct["name"], s)
			}
		}
	}
}

// TestAwsCloudControllerNodeOnlyNoServiceController holds that the cloud
// controller runs only its node controller: no service controller (no cloud
// load balancer through a Service), no route controller, and no RBAC on
// Services.
func TestAwsCloudControllerNodeOnlyNoServiceController(t *testing.T) {
	docs := awsRender(t, awsCharts[1])
	seen := false
	for _, ct := range awsContainers(docs) {
		var args []string
		for _, a := range append(asSlice(ct["command"]), asSlice(ct["args"])...) {
			if s, ok := a.(string); ok {
				args = append(args, s)
			}
		}
		for _, a := range args {
			if strings.HasPrefix(a, "--controllers=") {
				seen = true
				if a != "--controllers=cloud-node" {
					t.Errorf("cloud controller runs %q, want --controllers=cloud-node", a)
				}
			}
			if a == "--configure-cloud-routes=true" {
				t.Errorf("cloud controller configures cloud routes")
			}
		}
	}
	if !seen {
		t.Errorf("no container names its controllers: the default set includes the service controller")
	}
	for _, d := range docs {
		if d["kind"] != "ClusterRole" && d["kind"] != "Role" {
			continue
		}
		for _, r := range asSlice(d["rules"]) {
			rule, _ := r.(map[string]any)
			for _, res := range asSlice(rule["resources"]) {
				if s, _ := res.(string); s == "services" || s == "services/status" {
					meta, _ := d["metadata"].(map[string]any)
					t.Errorf("%s %v grants %v on %s", d["kind"], meta["name"], rule["verbs"], s)
				}
			}
		}
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
