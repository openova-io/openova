package bootstrapkit

// The storage driver, the cloud controller and the node autoscaler of the third
// cloud (AWS): the render of each Blueprint holds what a region of that cloud
// needs and nothing a front door must never get. Slots 55d (bp-aws-ebs-csi),
// 55e (bp-aws-cloud-controller) and 55f (bp-cluster-autoscaler-aws) are listed by the AWS overlay only; that is held
// by provider_pack_cld144_test.go.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// awsChart is one of the Blueprints, with the upstream chart it wraps.
type awsChart struct {
	dir      string
	release  string
	upstream string
}

var awsCharts = []awsChart{
	{dir: "platform/aws-ebs-csi/chart", release: "aws-ebs-csi", upstream: "aws-ebs-csi-driver-2.69.1.tgz"},
	{dir: "platform/aws-cloud-controller/chart", release: "aws-cloud-controller", upstream: "aws-cloud-controller-manager-0.0.12.tgz"},
	{dir: "platform/cluster-autoscaler-aws/chart", release: "cluster-autoscaler", upstream: "cluster-autoscaler-9.59.0.tgz"},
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

// TestAwsBlueprintsUpstreamByDigestImagesByDigestNoFrontDoor holds, for each
// Blueprint: the upstream chart archive is the one whose digest the values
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

// awsKitRender renders the cloud controller with the values of slot 55e, the
// pack's keys substituted as Flux's post-build substitution does: a key the
// values file of the region's first boot lacks is unset.
func awsKitRender(t *testing.T, vars map[string]string) []map[string]any {
	t.Helper()
	return awsSlotRender(t, "55e-bp-aws-cloud-controller.yaml", awsCharts[1], vars)
}

// awsSlotRender renders a chart with the substituted values of its slot file.
func awsSlotRender(t *testing.T, slot string, c awsChart, vars map[string]string) []map[string]any {
	t.Helper()
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(root, "clusters/_template/bootstrap-kit", slot)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := hccSubstitute(string(raw), vars)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := hccDecode(text)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := yaml.Marshal(rel.Spec.Values)
	if err != nil {
		t.Fatal(err)
	}
	valuesFile := filepath.Join(t.TempDir(), "slot-values.yaml")
	if err := os.WriteFile(valuesFile, vals, 0o600); err != nil {
		t.Fatal(err)
	}
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	dir := filepath.Join(root, c.dir)
	ensureChartDeps(t, helmBin, dir)
	docs, err := n184Render(helmBin, dir, c.release, "kube-system", valuesFile)
	if err != nil {
		t.Fatalf("%s: helm template with the values of %s: %v", c.dir, slot, err)
	}
	return docs
}

// TestAwsCloudControllerNodeOnlyNoServiceController holds that the cloud
// controller, as slot 55e installs it, runs its node controller and its route
// controller over the region's own pod range: the route controller writes one
// route per node pod range into the region's tagged table (the control
// plane's), so the control plane's host reaches pods on its workers. No
// service controller runs (no cloud load balancer through a Service), and no
// RBAC on Services. --allow-untagged-cloud is read only when the machine the
// controller runs on carries no cluster tag (the controller's main,
// cloudInitializer); the pack tags every machine, so a new region always
// filters by it.
func TestAwsCloudControllerNodeOnlyNoServiceController(t *testing.T) {
	const podCIDR = "10.43.0.0/16"
	docs := awsKitRender(t, map[string]string{"REGION_POD_CIDR": podCIDR, "REGION_CLOUD_ROUTES": "true"})
	awsCloudControllerArgs(t, docs, []string{"--controllers=cloud-node,route", "--configure-cloud-routes=true", "--cluster-cidr=" + podCIDR, "--allow-untagged-cloud=true"})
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

// TestAwsCloudControllerWithoutPodRangeRunsTheNodeController holds the cloud
// controller of a region first booted before the pack wrote its pod range and
// its route switch (REGION_POD_CIDR, REGION_CLOUD_ROUTES): the values file of
// that first boot lacks both, and its machines and public table carry no
// cluster tag. The route controller stays off (with the routes on, an empty
// --cluster-cidr stops the controller: k8s.io/cloud-provider app/core.go
// 102-119) and the node controller keeps running, the controller starting
// without a cluster tag as it did before.
func TestAwsCloudControllerWithoutPodRangeRunsTheNodeController(t *testing.T) {
	docs := awsKitRender(t, map[string]string{})
	awsCloudControllerArgs(t, docs, []string{"--controllers=cloud-node,route", "--configure-cloud-routes=false", "--cluster-cidr=", "--allow-untagged-cloud=true"})
}

// awsScalingVars are the keys the commit of a node pool with bounds writes into
// the region's variables document, as the AWS adapter states them
// (products/catalyst/bootstrap/api/internal/providers/aws/nodepool.go).
func awsScalingVars(t *testing.T) map[string]string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "products/catalyst/bootstrap/api/internal/providers/aws/nodepool.go"))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"SOVEREIGN_DEPLOYMENT_ID": "0123abcd0123abcd", "REGION_POD_CIDR": "10.43.0.0/16", "REGION_CLOUD_ROUTES": "true"}
	for _, key := range []string{"REGION_NODE_AUTOSCALER", "REGION_CLOUD_CONTROLLERS"} {
		m := regexp.MustCompile(`"` + key + `":\s*"([^"]+)"`).FindSubmatch(src) // the first is the switch-on value
		if m == nil {
			t.Fatalf("the AWS adapter does not write %s", key)
		}
		vars[key] = string(m[1])
	}
	return vars
}

// TestAwsRegionWithAPoolWithBoundsForgetsGoneMachines holds that the commit of
// a pool with bounds makes the cloud controller delete the node of a machine
// the autoscaler ended, with the right to do so, and changes nothing else of it.
func TestAwsRegionWithAPoolWithBoundsForgetsGoneMachines(t *testing.T) {
	docs := awsKitRender(t, awsScalingVars(t))
	awsCloudControllerArgs(t, docs, []string{"--controllers=cloud-node,route,cloud-node-lifecycle", "--configure-cloud-routes=true", "--cluster-cidr=10.43.0.0/16", "--allow-untagged-cloud=true"})
	may := false
	for _, d := range docs {
		if d["kind"] != "ClusterRole" {
			continue
		}
		for _, r := range asSlice(d["rules"]) {
			rule, _ := r.(map[string]any)
			for _, res := range asSlice(rule["resources"]) {
				for _, verb := range asSlice(rule["verbs"]) {
					may = may || res == "nodes" && (verb == "*" || verb == "delete")
				}
			}
		}
	}
	if !may {
		t.Error("the cloud controller may not delete a node")
	}
}

// TestAwsAutoscalerRunsOnlyWithAPoolWithBounds holds slot 55f: nothing is
// rendered in a region without a pool with bounds, and with one the autoscaler
// finds the groups by the installation's id, on the control plane's host
// network, whose machine alone holds the right to change them.
func TestAwsAutoscalerRunsOnlyWithAPoolWithBounds(t *testing.T) {
	const slot = "55f-bp-cluster-autoscaler-aws.yaml"
	if docs := awsSlotRender(t, slot, awsCharts[2], map[string]string{"SOVEREIGN_DEPLOYMENT_ID": "0123abcd0123abcd"}); len(docs) != 0 {
		t.Errorf("a region without a pool with bounds renders %d objects of the autoscaler, the first %v", len(docs), docs[0]["kind"])
	}
	docs := awsSlotRender(t, slot, awsCharts[2], awsScalingVars(t))
	deployments := 0
	for _, d := range docs {
		if d["kind"] == "Secret" || d["kind"] == "Service" {
			t.Errorf("the autoscaler renders a %v", d["kind"])
		}
		if d["kind"] != "Deployment" {
			continue
		}
		deployments++
		pod := asMap(ppGet(d, "spec", "template", "spec"))
		if pod["hostNetwork"] != true || ppGet(pod, "nodeSelector", "node-role.kubernetes.io/control-plane") != "true" {
			t.Errorf("the autoscaler does not run on the control plane's host network: hostNetwork %v, nodeSelector %v", pod["hostNetwork"], pod["nodeSelector"])
		}
		args := map[string]bool{}
		for _, ct := range awsContainers([]map[string]any{d}) {
			for _, a := range append(asSlice(ct["command"]), asSlice(ct["args"])...) {
				args[fmt.Sprint(a)] = true
			}
		}
		for _, want := range []string{
			"--cloud-provider=aws",
			"--node-group-auto-discovery=asg:tag=k8s.io/cluster-autoscaler/enabled,k8s.io/cluster-autoscaler/0123abcd0123abcd",
			"--scale-down-unneeded-time=10m",
			"--skip-nodes-with-local-storage=false",
			"--skip-nodes-with-system-pods=false",
		} {
			if !args[want] {
				t.Errorf("the autoscaler lacks %s: %v", want, args)
			}
		}
	}
	if deployments != 1 {
		t.Errorf("%d Deployments, want 1", deployments)
	}
}

// TestAwsAutoscalerCloudCallsWereReadForThisVersion holds that somebody read
// the cloud calls of the autoscaler that runs: the list names its image, and
// the calls the list marks as granted are the rights the module of a pool gives
// it. Another version is red until its calls were read and the list says so.
func TestAwsAutoscalerCloudCallsWereReadForThisVersion(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(root, "platform/cluster-autoscaler-aws/cloud-calls.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var read struct {
		ReadForImage string `yaml:"readForImage"`
		Calls        []struct {
			Call, When string
			Granted    bool
		}
	}
	if err := yaml.Unmarshal(raw, &read); err != nil {
		t.Fatal(err)
	}
	containers := awsContainers(awsRender(t, awsCharts[2]))
	if len(containers) != 1 || containers[0]["image"] != read.ReadForImage {
		t.Errorf("the chart runs %v and the cloud calls were read for %s: read the AWS provider of the new version, correct platform/cluster-autoscaler-aws/cloud-calls.yaml and the module's policy, and write the new image into its key readForImage", containers, read.ReadForImage)
	}
	var granted []string
	for _, c := range read.Calls {
		if c.Call == "" || c.When == "" {
			t.Errorf("the entry %+v names no call or not when it is made", c)
		}
		if c.Granted {
			granted = append(granted, c.Call)
		}
	}
	module, err := os.ReadFile(filepath.Clean(filepath.Join(root, "infra/providers/aws/day2/nodepool/scaling.tf")))
	if err != nil {
		t.Fatal(err)
	}
	_, policy, found := strings.Cut(string(module), "resource \"aws_iam_role_policy\" \"scaler\"")
	if !found {
		t.Fatal("scaling.tf holds no policy of the autoscaler")
	}
	var rights []string
	for _, m := range regexp.MustCompile(`"([a-z0-9]+:[A-Z][A-Za-z]+)"`).FindAllStringSubmatch(policy, -1) {
		rights = append(rights, m[1])
	}
	slices.Sort(granted)
	slices.Sort(rights)
	if len(rights) == 0 || !slices.Equal(granted, rights) {
		t.Errorf("the module gives the autoscaler %v and the list marks %v as granted", rights, granted)
	}
}

// awsRoutesListedSince is, per minor version 1.x of the upstream controller,
// the first patch release whose ListRoutes works with more than one route to a
// machine in the table. Before it the listing asks for all machines in one call
// of a batcher that takes one ("expected to receive a single instance only,
// found N"), so the route controller writes its routes in its first pass and
// fails every later one: a node added later gets no route and a removed node
// keeps its route. kubernetes/cloud-provider-aws issue 1351, pull request 1388;
// commits f1c1606 (1.34), 36e4399 (1.35), c0ed16e (1.36), 7e2c805 (1.37).
var awsRoutesListedSince = map[int]int{34: 4, 35: 3, 36: 1}

// awsListsManyRoutes reports whether a controller image reference carries a
// released version tag that lists a table with many routes.
func awsListsManyRoutes(image string) bool {
	ref, _, _ := strings.Cut(image, "@")
	tag := ref[strings.LastIndex(ref, ":")+1:]
	var minor, patch int
	if _, err := fmt.Sscanf(tag, "v1.%d.%d", &minor, &patch); err != nil || tag != fmt.Sprintf("v1.%d.%d", minor, patch) {
		return false
	}
	if first, ok := awsRoutesListedSince[minor]; ok {
		return patch >= first
	}
	return minor >= 37
}

// TestAwsCloudControllerListsManyRoutes holds that the controller slot 55e
// installs is a release whose route controller keeps working after its first
// pass, with any number of nodes.
func TestAwsCloudControllerListsManyRoutes(t *testing.T) {
	for image, want := range map[string]bool{
		"r/ccm:v1.35.0@sha256:00": false,
		"r/ccm:v1.35.2":           false,
		"r/ccm:v1.35.3@sha256:00": true,
		"r/ccm:v1.36.0":           false,
		"r/ccm:v1.37.0":           true,
		"r/ccm:v1.33.5":           false,
		"r/ccm:v1.36.1-rc.0":      false,
		"r/ccm:latest":            false,
	} {
		if got := awsListsManyRoutes(image); got != want {
			t.Errorf("awsListsManyRoutes(%q) = %v, want %v", image, got, want)
		}
	}
	docs := awsKitRender(t, map[string]string{"REGION_POD_CIDR": "10.43.0.0/16", "REGION_CLOUD_ROUTES": "true"})
	containers := awsContainers(docs)
	if len(containers) == 0 {
		t.Fatal("the render with the values of slot 55e has no container")
	}
	for _, ct := range containers {
		if image, _ := ct["image"].(string); !awsListsManyRoutes(image) {
			t.Errorf("container %v runs %q: its route controller fails every pass once the table has two routes to machines (awsRoutesListedSince)", ct["name"], image)
		}
	}
}

// awsCloudControllerArgs holds that the cloud controller of a render has each
// wanted argument and no other value of the same flags.
func awsCloudControllerArgs(t *testing.T, docs []map[string]any, wanted []string) {
	t.Helper()
	want := map[string]bool{}
	flags := map[string]string{}
	for _, w := range wanted {
		want[w] = false
		flags[strings.SplitN(w, "=", 2)[0]] = w
	}
	containers := awsContainers(docs)
	if len(containers) == 0 {
		t.Fatal("the render with the values of slot 55e has no container")
	}
	for _, ct := range containers {
		for _, a := range append(asSlice(ct["command"]), asSlice(ct["args"])...) {
			s, ok := a.(string)
			if !ok {
				continue
			}
			if _, ok := want[s]; ok {
				want[s] = true
				continue
			}
			if w, ok := flags[strings.SplitN(s, "=", 2)[0]]; ok {
				t.Errorf("cloud controller has %q, want %s", s, w)
			}
		}
	}
	for _, w := range wanted {
		if !want[w] {
			t.Errorf("the cloud controller as slot 55e installs it lacks %s", w)
		}
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
